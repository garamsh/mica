package identity_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
)

var now = time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newCA(t *testing.T) ca {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return ca{cert: cert, key: key, pool: pool}
}

func (c ca) issue(t *testing.T, cn string, serial int64, notAfter time.Time, units ...string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: cn, OrganizationalUnit: units},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func TestRoleOf(t *testing.T) {
	c := newCA(t)
	tests := []struct {
		name    string
		units   []string
		want    identity.Role
		wantErr bool
	}{
		{"operator", []string{"operator"}, identity.RoleOperator, false},
		{"host", []string{"host"}, identity.RoleHost, false},
		{"none", nil, "", true},
		{"two", []string{"operator", "root"}, "", true},
		{"unknown", []string{"admin"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cert, _ := c.issue(t, "x", 10, now.Add(time.Hour), tt.units...)
			got, err := identity.RoleOf(cert)
			if tt.wantErr {
				assert.ErrorIs(t, err, identity.ErrRole)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAuthenticate(t *testing.T) {
	c := newCA(t)
	cert, _ := c.issue(t, "alice", 0xab, now.Add(time.Hour), "operator")
	chains := [][]*x509.Certificate{{cert, c.cert}}

	id, err := identity.Authenticate(chains, nil)
	require.NoError(t, err)
	assert.Equal(t, identity.Identity{Subject: "alice", Role: identity.RoleOperator, Serial: "ab", NotAfter: cert.NotAfter, PublicKey: cert.PublicKey}, id, "the identity carries when the certificate expires and its key")

	_, err = identity.Authenticate(chains, &identity.CRL{Serials: []string{"ab"}})
	assert.ErrorIs(t, err, identity.ErrRevoked)

	_, err = identity.Authenticate(chains, &identity.CRL{Serials: []string{"cd"}})
	assert.NoError(t, err)

	_, err = identity.Authenticate(nil, nil)
	assert.ErrorIs(t, err, identity.ErrNoChain)
}

func TestAuthenticate_ACallerRevokedByNameIsRefusedForEveryCertificateIssuedBeforeTheRevocation(t *testing.T) {
	c := newCA(t)
	cert, _ := c.issue(t, "ws-provider", 0xab, now.Add(time.Hour), "caller") // NotBefore now-1h
	chains := [][]*x509.Certificate{{cert, c.cert}}

	_, err := identity.Authenticate(chains, &identity.CRL{Callers: map[string]time.Time{"ws-provider": now}})
	assert.ErrorIs(t, err, identity.ErrRevoked, "issued before the revocation")
	_, err = identity.Authenticate(chains, &identity.CRL{Callers: map[string]time.Time{"ws-provider": cert.NotBefore}})
	assert.ErrorIs(t, err, identity.ErrRevoked, "issued at the revocation")
	_, err = identity.Authenticate(chains, &identity.CRL{Callers: map[string]time.Time{"ws-provider": cert.NotBefore.Add(-time.Second)}})
	assert.NoError(t, err, "control: issued after the revocation, as a new registration is")
	_, err = identity.Authenticate(chains, &identity.CRL{Callers: map[string]time.Time{"other": now}})
	assert.NoError(t, err, "control: another caller's revocation")

	op, _ := c.issue(t, "ws-provider", 0xac, now.Add(time.Hour), "operator")
	_, err = identity.Authenticate([][]*x509.Certificate{{op, c.cert}}, &identity.CRL{Callers: map[string]time.Time{"ws-provider": now}})
	assert.NoError(t, err, "a revoked caller's name revokes no other role's certificate")
}

// opaqueSigner hides the type of the key it signs with, as a KMS or HSM key does.
type opaqueSigner struct{ crypto.Signer }

func TestCRL(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signed, err := identity.SignCRL(priv, identity.CRL{Seq: 5, IssuedAt: now, Serials: []string{"1f"}})
	require.NoError(t, err)

	crl, err := identity.VerifyCRL(pub, signed)
	require.NoError(t, err)
	assert.Equal(t, uint64(5), crl.Seq)
	assert.True(t, crl.Revokes("1f"))
	assert.False(t, crl.Revokes("20"))

	t.Run("through crypto.Signer", func(t *testing.T) {
		wrapped, err := identity.SignCRL(opaqueSigner{priv}, identity.CRL{Seq: 6, IssuedAt: now})
		require.NoError(t, err, "a key that is not ed25519.PrivateKey, as a KMS key is not, signs the list")
		got, err := identity.VerifyCRL(pub, wrapped)
		require.NoError(t, err)
		assert.Equal(t, uint64(6), got.Seq)
	})
	t.Run("not Ed25519", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		_, err = identity.SignCRL(key, identity.CRL{Seq: 6, IssuedAt: now})
		assert.ErrorContains(t, err, "not Ed25519", "a list VerifyCRL cannot take is not signed")
	})
	t.Run("another key", func(t *testing.T) {
		other, _, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		_, err = identity.VerifyCRL(other, signed)
		assert.ErrorIs(t, err, identity.ErrCRLSignature)
	})
	t.Run("tampered", func(t *testing.T) {
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(signed, &raw))
		body := strings.Replace(string(raw["crl"]), `"1f"`, `"20"`, 1)
		raw["crl"] = json.RawMessage(body)
		tampered, err := json.Marshal(raw)
		require.NoError(t, err)
		_, err = identity.VerifyCRL(pub, tampered)
		assert.ErrorIs(t, err, identity.ErrCRLSignature)
	})
	t.Run("not json", func(t *testing.T) {
		_, err := identity.VerifyCRL(pub, []byte("x"))
		assert.Error(t, err)
	})
	t.Run("sequence", func(t *testing.T) {
		assert.NoError(t, crl.CheckSeq(5))
		assert.NoError(t, crl.CheckSeq(4))
		assert.ErrorIs(t, crl.CheckSeq(6), identity.ErrCRLStale)
	})
	t.Run("nil list revokes nothing", func(t *testing.T) {
		var none *identity.CRL
		assert.False(t, none.Revokes("1f"))
	})
}

func TestRoleOf_RefusesTheExposerRoleThatNaruNoLongerIssues(t *testing.T) {
	cert, _ := newCA(t).issue(t, "exposer.lab", 10, now.Add(time.Hour), "exposer")

	_, err := identity.RoleOf(cert)

	assert.ErrorIs(t, err, identity.ErrRole)
	assert.False(t, identity.Role("exposer").Valid())
}

func TestPersonAccess(t *testing.T) {
	c := newCA(t)
	tests := []struct {
		name  string
		units []string
		want  identity.Access
	}{
		{"root", []string{"root"}, identity.AccessWrite},
		{"operator", []string{"operator"}, identity.AccessWrite},
		{"reader", []string{"reader"}, identity.AccessRead},
		{"automation", []string{"automation"}, identity.AccessRead},
		{"host", []string{"host"}, identity.AccessNone},
		{"orch", []string{"orch"}, identity.AccessNone},
		{"an unknown unit", []string{"wizard"}, identity.AccessNone},
		{"two units", []string{"operator", "root"}, identity.AccessNone},
		{"no unit", nil, identity.AccessNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cert, _ := c.issue(t, "someone", 7, now.Add(time.Hour), tt.units...)

			assert.Equal(t, tt.want, identity.PersonAccess(cert))
		})
	}
}

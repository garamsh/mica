package identity_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
)

func TestAuthenticate_APersonRevokedByNameIsRefusedForEveryCertificateIssuedBeforeTheRevocation(t *testing.T) {
	c := newCA(t)
	for _, role := range []string{"root", "operator", "reader", "automation"} {
		cert, _ := c.issue(t, "alice", 0xab, now.Add(time.Hour), role) // NotBefore now-1h
		chains := [][]*x509.Certificate{{cert, c.cert}}
		_, err := identity.Authenticate(chains, &identity.CRL{People: map[string]time.Time{"alice": now}})
		assert.ErrorIs(t, err, identity.ErrRevoked, "%s issued before the revocation", role)
		_, err = identity.Authenticate(chains, &identity.CRL{People: map[string]time.Time{"alice": cert.NotBefore}})
		assert.ErrorIs(t, err, identity.ErrRevoked, "%s issued at the revocation", role)
		_, err = identity.Authenticate(chains, &identity.CRL{People: map[string]time.Time{"alice": cert.NotBefore.Add(-time.Second)}})
		assert.NoError(t, err, "control: %s issued after the revocation", role)
		_, err = identity.Authenticate(chains, &identity.CRL{Callers: map[string]time.Time{"alice": now}})
		assert.NoError(t, err, "control: a caller's revocation of the name revokes no %s", role)
	}
	for _, role := range []string{"caller", "host", "orch"} {
		cert, _ := c.issue(t, "alice", 0xac, now.Add(time.Hour), role)
		_, err := identity.Authenticate([][]*x509.Certificate{{cert, c.cert}}, &identity.CRL{People: map[string]time.Time{"alice": now}})
		assert.NoError(t, err, "a person's name revokes no %s certificate", role)
	}
}

func TestLiveNonceTakesOnlyANonceNotExpired(t *testing.T) {
	crl := &identity.CRL{Nonces: map[string]time.Time{
		"renew-person:ab:k2": now.Add(time.Hour), "renew-person:ab:k1": now.Add(time.Hour),
		"renew-person:cd:k3": now.Add(-time.Hour), "renew-person:abc:k4": now.Add(time.Hour),
	}}
	assert.True(t, crl.LiveNonce("renew-person:ab:k1", now))
	assert.False(t, crl.LiveNonce("renew-person:cd:k3", now), "an expired nonce is not taken")
	assert.False(t, crl.LiveNonce("renew-person:ab:k9", now))
	assert.False(t, (*identity.CRL)(nil).LiveNonce("renew-person:ab:k1", now))
}

// personCert is a person certificate of c for alice with NotBefore at notBefore and the URIs.
func personCert(t *testing.T, c ca, notBefore time.Time, uris ...*url.URL) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(0x77), Subject: pkix.Name{CommonName: "alice", OrganizationalUnit: []string{"operator"}},
		NotBefore: notBefore, NotAfter: now.Add(time.Hour), URIs: uris, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

package identity_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
)

// revokeBody is the body the tests sign: any JSON value a request carries.
type revokeBody struct {
	Serial string `json:"serial"`
}

// The actions the tests sign requests for; VerifyRequest takes any.
const (
	actionRevoke = "revoke"
	actionOther  = "other"
)

func TestRequest(t *testing.T) {
	c := newCA(t)
	root, rootKey := c.issue(t, "root", 10, now.Add(time.Hour), "root")
	other := newCA(t)
	foreign, foreignKey := other.issue(t, "root", 11, now.Add(time.Hour), "root")
	body := revokeBody{Serial: "abc"}

	good, err := identity.SignRequest(actionRevoke, body, now.Add(time.Minute), rootKey, root)
	require.NoError(t, err)

	t.Run("a request for the action verifies and carries its body", func(t *testing.T) {
		id, raw, err := identity.VerifyRequest(good, actionRevoke, c.pool, nil, now)
		require.NoError(t, err)
		assert.Equal(t, identity.RoleRoot, id.Role)
		var got revokeBody
		require.NoError(t, json.Unmarshal(raw, &got))
		assert.Equal(t, body, got)
	})
	t.Run("another action is refused", func(t *testing.T) {
		_, _, err := identity.VerifyRequest(good, actionOther, c.pool, nil, now)
		assert.ErrorIs(t, err, identity.ErrRequestAction)
	})
	t.Run("an expired request is refused", func(t *testing.T) {
		_, _, err := identity.VerifyRequest(good, actionRevoke, c.pool, nil, now.Add(time.Minute))
		assert.ErrorIs(t, err, identity.ErrRequestExpired)
	})
	t.Run("a revoked signer is refused", func(t *testing.T) {
		crl := &identity.CRL{Serials: []string{identity.SerialOf(root)}}
		_, _, err := identity.VerifyRequest(good, actionRevoke, c.pool, crl, now)
		assert.ErrorIs(t, err, identity.ErrRevoked)
	})
	t.Run("a certificate of another authority is refused", func(t *testing.T) {
		data, err := identity.SignRequest(actionRevoke, body, now.Add(time.Minute), foreignKey, foreign)
		require.NoError(t, err)
		_, _, err = identity.VerifyRequest(data, actionRevoke, c.pool, nil, now)
		assert.Error(t, err)
		_, _, err = identity.VerifyRequest(data, actionRevoke, other.pool, nil, now)
		assert.NoError(t, err, "control: the same request verifies against its own authority")
	})
	t.Run("a certificate not for client authentication is refused", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(12), Subject: pkix.Name{CommonName: "root", OrganizationalUnit: []string{"root"}},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, c.cert, &key.PublicKey, c.key)
		require.NoError(t, err)
		server, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		data, err := identity.SignRequest(actionRevoke, body, now.Add(time.Minute), key, server)
		require.NoError(t, err)
		_, _, err = identity.VerifyRequest(data, actionRevoke, c.pool, nil, now)
		assert.Error(t, err)
	})
	t.Run("a changed body is refused", func(t *testing.T) {
		var s map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(good, &s))
		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(s["request"], &req))
		req["body"] = json.RawMessage(`{"serial":"def"}`)
		s["request"], err = json.Marshal(req)
		require.NoError(t, err)
		tampered, err := json.Marshal(s)
		require.NoError(t, err)
		_, _, err = identity.VerifyRequest(tampered, actionRevoke, c.pool, nil, now)
		assert.ErrorIs(t, err, identity.ErrRequestSignature)
	})
}

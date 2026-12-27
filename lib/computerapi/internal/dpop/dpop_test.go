package dpop_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi/internal/dpop"
)

func TestVerify(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	jkt, err := dpop.Thumbprint(&priv.PublicKey)
	require.NoError(t, err)
	otherJKT, err := dpop.Thumbprint(&other.PublicKey)
	require.NoError(t, err)
	const url = "https://node/c/session"
	proof, err := dpop.Sign(priv, "GET", url, "token", "n1")
	require.NoError(t, err)

	require.NoError(t, dpop.Verify(proof, jkt, "GET", url, "token", "n1"))
	assert.Error(t, dpop.Verify(proof, otherJKT, "GET", url, "token", "n1"), "another key")
	assert.Error(t, dpop.Verify(proof, jkt, "POST", url, "token", "n1"), "another method")
	assert.Error(t, dpop.Verify(proof, jkt, "GET", url+"/x", "token", "n1"), "another URL")
	assert.Error(t, dpop.Verify(proof, jkt, "GET", url, "token2", "n1"), "another token")
	assert.Error(t, dpop.Verify(proof, jkt, "GET", url, "token", "n2"), "another nonce")
	last := "A"
	if proof[len(proof)-2:len(proof)-1] == last {
		last = "B"
	}
	assert.Error(t, dpop.Verify(proof[:len(proof)-2]+last+proof[len(proof)-1:], jkt, "GET", url, "token", "n1"), "another signature")
}

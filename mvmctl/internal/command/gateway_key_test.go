package command_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/sealed"
)

// gatewayKeyFiles writes a new X25519 key's public half and its private half to files in dir, as
// openssl pkey -pubout and genpkey write them.
func gatewayKeyFiles(t *testing.T, dir string) (pub, priv string, id string) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	pder, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	require.NoError(t, err)
	sder, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	pub, priv = filepath.Join(dir, "gateway.pub.pem"), filepath.Join(dir, "gateway.pem")
	require.NoError(t, os.WriteFile(pub, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pder}), 0o644))
	require.NoError(t, os.WriteFile(priv, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: sder}), 0o600))
	return pub, priv, sealed.KeyID(k.PublicKey().Bytes())
}

func TestGatewayKey_AddsListsAndRemovesAKeyByItsID(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "operator")
	pub, _, id := gatewayKeyFiles(t, t.TempDir())

	out, err := run(t, op.args(f, "gateway-key", "add", pub)...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "gateway key "+id+" added")
	out, err = run(t, op.args(f, "gateway-key", "list")...)
	require.NoError(t, err, out)
	assert.Contains(t, out, id)
	assert.Contains(t, out, sealed.Algorithm)
	out, err = run(t, op.args(f, "gateway-key", "remove", id)...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "gateway key "+id+" removed")
	_, err = run(t, op.args(f, "gateway-key", "remove", "in-use")...)
	require.Error(t, err, "orch refuses a key a secret is sealed to")
	assert.Contains(t, err.Error(), "sealed to the gateway key")

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, []string{id}, f.deletedKeys)
}

func TestGatewayKeyAdd_SendsNothingButAnX25519PublicKey(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "operator")
	dir := t.TempDir()
	_, priv, _ := gatewayKeyFiles(t, dir)
	junk := filepath.Join(dir, "junk")
	require.NoError(t, os.WriteFile(junk, []byte("not a key"), 0o644))
	big := filepath.Join(dir, "big")
	require.NoError(t, os.WriteFile(big, make([]byte, 8192), 0o644))

	for what, file := range map[string]string{"a private key": priv, "not PEM": junk, "a file above the bound": big, "no file": filepath.Join(dir, "none")} {
		_, err := run(t, op.args(f, "gateway-key", "add", file)...)
		assert.Error(t, err, what)
	}
	_, err := run(t, op.args(f, "gateway-key", "add")...)
	assert.Error(t, err, "no file named")

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Empty(t, f.postedKeys, "nothing reached orch, a private key least of all")
}

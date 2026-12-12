package machines_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

// testKey is the gateway key the tests' secrets are sealed to, testKeyID its ID, and rotated a
// second sealed value.
var (
	testKey   = newGatewayKey()
	testKeyID = sealed.KeyID(testKey.PublicKey().Bytes())
	rotated   = sealedOf("ghp_ROTATED_2d0c")
)

func newGatewayKey() *ecdh.PrivateKey {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
}

// publicPEM is k's public key as openssl pkey -pubout writes it.
func publicPEM(k *ecdh.PrivateKey) []byte {
	der, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// sealedOf is a sealed value of the right form whose base64 holds text, which a test searches
// answers and logs for. Orch checks the form only: it cannot open a sealed value.
func sealedOf(text string) string {
	return base64.StdEncoding.EncodeToString([]byte(text + strings.Repeat("-", 64)))
}

// addKey adds testKey, which the secrets are sealed to.
func (r *rig) addKey() {
	r.t.Helper()
	_, _, err := r.svc.AddGatewayKey(r.t.Context(), publicPEM(testKey))
	require.NoError(r.t, err)
}

// fieldOf is the field of the FieldError err is.
func fieldOf(t *testing.T, err error) string {
	t.Helper()
	var fe *machineapi.FieldError
	require.ErrorAs(t, err, &fe)
	return fe.Field
}

func TestGatewayKeys_AreAddedFromTheirPEMListedByIDAndRefusedWhenNotAnX25519PublicKey(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	k, created, err := r.svc.AddGatewayKey(ctx, publicPEM(testKey))
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, machineapi.NewGatewayKey(testKey.PublicKey().Bytes()), k)
	_, created, err = r.svc.AddGatewayKey(ctx, publicPEM(testKey))
	require.NoError(t, err)
	assert.False(t, created, "a key orch holds is answered again")
	other := newGatewayKey()
	_, _, err = r.svc.AddGatewayKey(ctx, publicPEM(other))
	require.NoError(t, err)
	keys, err := r.svc.GatewayKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	assert.Less(t, keys[0].ID, keys[1].ID, "ordered by ID")

	der, err := x509.MarshalPKCS8PrivateKey(other)
	require.NoError(t, err)
	for name, b := range map[string][]byte{
		"not PEM":       []byte("ssh-ed25519 AAAA"),
		"a private key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		"not PKIX":      pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("junk")}),
	} {
		_, _, err := r.svc.AddGatewayKey(ctx, b)
		assert.Equal(t, "publicKey", fieldOf(t, err), name)
		assert.NotContains(t, err.Error(), string(der), name)
	}
	keys, err = r.svc.GatewayKeys(ctx)
	require.NoError(t, err)
	assert.Len(t, keys, 2, "a refused key is not added")
}

func TestPutSecret_RefusesAPlaintextValueAndAKeyIDOrchDoesNotHold(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	put := machineapi.SecretRequest{Sealed: boundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}}
	_, _, err := r.svc.PutSecret(ctx, "garam", "github", put)
	assert.Equal(t, "keyId", fieldOf(t, err), "no key is held")

	r.addKey()
	plain := put
	plain.Value = "ghp_PLAINTEXT_5e1d"
	_, _, err = r.svc.PutSecret(ctx, "garam", "github", plain)
	assert.Equal(t, "value", fieldOf(t, err))
	assert.NotContains(t, err.Error(), "ghp_PLAINTEXT_5e1d")

	other := put
	other.KeyID = sealed.KeyID(newGatewayKey().PublicKey().Bytes())
	_, _, err = r.svc.PutSecret(ctx, "garam", "github", other)
	assert.Equal(t, "keyId", fieldOf(t, err), "a key orch was never given")

	_, err = r.store.Secret(ctx, "garam", "github")
	assert.ErrorIs(t, err, machines.ErrNotFound, "no refused put is stored")
	_, created, err := r.svc.PutSecret(ctx, "garam", "github", put)
	require.NoError(t, err)
	assert.True(t, created)
}

func TestPutSecret_RefusesTheHeldSealWithAFieldItBindsChangedAndTakesANewSeal(t *testing.T) {
	r := newRig(t)
	r.addKey()
	ctx := t.Context()
	put := machineapi.SecretRequest{Sealed: boundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"},
		Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: &machineapi.OAuthRefresh{
			TokenURL: "https://auth.example/token", ClientID: "cid", ClientAuth: machineapi.ClientAuthBasic, SealedClientSecret: clientSecret,
		}}
	_, _, err := r.svc.PutSecret(ctx, "garam", "oauth", put)
	require.NoError(t, err)
	_, created, err := r.svc.PutSecret(ctx, "garam", "oauth", put)
	require.NoError(t, err, "the same seal with the same fields")
	assert.False(t, created)

	hosts := put.Clone()
	hosts.Hosts = []string{"evil.example"}
	_, _, err = r.svc.PutSecret(ctx, "garam", "oauth", hosts)
	assert.Equal(t, "sealed", fieldOf(t, err), "the held seal with another host list")

	client := put.Clone()
	client.Sealed = rotated
	client.OAuthRefresh.TokenURL = "https://evil.example/token"
	_, _, err = r.svc.PutSecret(ctx, "garam", "oauth", client)
	assert.Equal(t, "oauthRefresh.sealedClientSecret", fieldOf(t, err), "the held client secret with another token URL")

	stored, err := r.store.Secret(ctx, "garam", "oauth")
	require.NoError(t, err)
	assert.Equal(t, put, stored.SecretRequest, "a refused put leaves the secret as it was")

	fresh := hosts.Clone()
	fresh.Sealed = rotated
	fresh.OAuthRefresh.SealedClientSecret = sealedOf("cs_RESEALED_0b7e")
	_, _, err = r.svc.PutSecret(ctx, "garam", "oauth", fresh)
	require.NoError(t, err, "a new seal of both with the new fields")
}

func TestDeleteGatewayKey_IsRefusedWhileASecretIsSealedToIt(t *testing.T) {
	r := newRig(t)
	r.addKey()
	ctx := t.Context()
	_, _, err := r.svc.PutSecret(ctx, "garam", "github", machineapi.SecretRequest{Sealed: boundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}})
	require.NoError(t, err)

	err = r.svc.DeleteGatewayKey(ctx, testKeyID)
	require.ErrorIs(t, err, machines.ErrGatewayKeyInUse)
	keys, err := r.svc.GatewayKeys(ctx)
	require.NoError(t, err)
	assert.Len(t, keys, 1, "the key stays")

	require.NoError(t, r.svc.DeleteSecret(ctx, "garam", "github"))
	require.NoError(t, r.svc.DeleteGatewayKey(ctx, testKeyID))
	err = r.svc.DeleteGatewayKey(ctx, testKeyID)
	assert.True(t, errors.Is(err, machines.ErrNotFound), "a key orch no longer holds")

	_, _, err = r.svc.PutSecret(ctx, "garam", "github", machineapi.SecretRequest{Sealed: boundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}})
	assert.Equal(t, "keyId", fieldOf(t, err), "a secret is not sealed to a deleted key")
}

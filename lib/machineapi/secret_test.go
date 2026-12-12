package machineapi_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// pair returns a new gateway key pair.
func pair(t *testing.T) (*ecdh.PrivateKey, machineapi.GatewayKey) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	return k, machineapi.NewGatewayKey(k.PublicKey().Bytes())
}

func oauthRequest() machineapi.SecretRequest {
	return machineapi.SecretRequest{Hosts: []string{"b.example.test", "a.example.test"}, Provider: machineapi.ProviderOAuthRefresh,
		OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://idp.example.test/t", ClientID: "c", ClientAuth: machineapi.ClientAuthBasic, Scope: "read"}}
}

func TestSealSecret_OpensForTheCallerTheNameAndTheFieldsItWasSealedWithAlone(t *testing.T) {
	priv, key := pair(t)
	r, err := machineapi.SealSecret(key, "garam", "llm", oauthRequest(), []byte("refresh"), []byte("client"))
	require.NoError(t, err)
	require.NoError(t, r.Check(), "a sealed request is one a PUT takes")
	assert.Equal(t, key.ID, r.KeyID)
	assert.Empty(t, r.Value)
	f := r.Fields("garam", "llm")
	v, err := sealed.Open(priv, infoOf(t, f, sealed.ValueLabel), r.Sealed)
	require.NoError(t, err)
	assert.Equal(t, "refresh", string(v))
	cs, err := sealed.Open(priv, infoOf(t, f, sealed.ClientSecretLabel), r.OAuthRefresh.SealedClientSecret)
	require.NoError(t, err)
	assert.Equal(t, "client", string(cs))
	_, err = sealed.Open(priv, infoOf(t, f, sealed.ClientSecretLabel), r.Sealed)
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "the value does not open as the client secret")

	other, _ := pair(t)
	_, err = sealed.Open(other, infoOf(t, f, sealed.ValueLabel), r.Sealed)
	assert.ErrorIs(t, err, sealed.ErrNotOpened, "another key")
	for what, info := range map[string][]byte{
		"another caller": infoOf(t, r.Fields("functions", "llm"), sealed.ValueLabel),
		"another name":   infoOf(t, r.Fields("garam", "other"), sealed.ValueLabel),
	} {
		_, err = sealed.Open(priv, info, r.Sealed)
		assert.ErrorIs(t, err, sealed.ErrNotOpened, what)
	}
	_, err = machineapi.SealSecret(machineapi.GatewayKey{ID: key.ID, PublicKey: key.PublicKey, Algorithm: "rsa"}, "garam", "llm", oauthRequest(), []byte("v"), nil)
	assert.Error(t, err, "a key of another algorithm")
}

// Every field but the value reaches the info, so changing any of them needs a new seal: a mapping
// that dropped one would let whoever writes the server's store change it under a seal.
func TestSecretRequestFields_BindsEveryFieldButTheValue(t *testing.T) {
	base := oauthRequest()
	info := func(r machineapi.SecretRequest) string {
		return string(infoOf(t, r.Fields("garam", "llm"), sealed.ValueLabel))
	}
	same := base.Clone()
	same.Hosts = []string{"a.example.test", "b.example.test"}
	same.KeyID, same.Sealed = "other", "other"
	same.OAuthRefresh.SealedClientSecret = "other"
	assert.Equal(t, info(base), info(same), "the hosts' order, the key and the sealed bytes are bound by none")
	app := machineapi.SecretRequest{Hosts: base.Hosts, Provider: machineapi.ProviderGitHubApp, GitHubApp: &machineapi.GitHubApp{AppID: 1, InstallationID: 2}}
	for what, r := range map[string]machineapi.SecretRequest{
		"hosts":                   {Hosts: base.Hosts[:1], Provider: base.Provider, OAuthRefresh: base.OAuthRefresh},
		"body":                    {Hosts: base.Hosts, Body: true, Provider: base.Provider, OAuthRefresh: base.OAuthRefresh},
		"query":                   {Hosts: base.Hosts, Query: true, Provider: base.Provider, OAuthRefresh: base.OAuthRefresh},
		"provider":                {Hosts: base.Hosts},
		"oauthRefresh.tokenUrl":   {Hosts: base.Hosts, Provider: base.Provider, OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://evil.example.test/t", ClientID: "c", ClientAuth: machineapi.ClientAuthBasic, Scope: "read"}},
		"oauthRefresh.clientId":   {Hosts: base.Hosts, Provider: base.Provider, OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://idp.example.test/t", ClientID: "d", ClientAuth: machineapi.ClientAuthBasic, Scope: "read"}},
		"oauthRefresh.clientAuth": {Hosts: base.Hosts, Provider: base.Provider, OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://idp.example.test/t", ClientID: "c", ClientAuth: machineapi.ClientAuthPost, Scope: "read"}},
		"oauthRefresh.scope":      {Hosts: base.Hosts, Provider: base.Provider, OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://idp.example.test/t", ClientID: "c", ClientAuth: machineapi.ClientAuthBasic}},
	} {
		assert.NotEqual(t, info(base), info(r), what)
	}
	for what, a := range map[string]machineapi.GitHubApp{
		"githubApp.appId":          {AppID: 3, InstallationID: 2},
		"githubApp.installationId": {AppID: 1, InstallationID: 3},
		"githubApp.api":            {AppID: 1, InstallationID: 2, API: "https://ghe.example.test/api/v3"},
	} {
		r := app.Clone()
		r.GitHubApp = &a
		assert.NotEqual(t, info(app), info(r), what)
	}
}

func TestSecretRequestCheck_RefusesAPlaintextValueOrClientSecret(t *testing.T) {
	_, key := pair(t)
	r, err := machineapi.SealSecret(key, "garam", "llm", oauthRequest(), []byte("refresh"), []byte("client"))
	require.NoError(t, err)
	plain := r.Clone()
	plain.Value = "refresh"
	clientSecret := r.Clone()
	clientSecret.OAuthRefresh.ClientSecret = "client"
	for what, x := range map[string]struct {
		r     machineapi.SecretRequest
		field string
	}{
		"a plaintext value":         {plain, "value"},
		"a plaintext client secret": {clientSecret, "oauthRefresh.clientSecret"},
	} {
		err := x.r.Check()
		var field *machineapi.FieldError
		require.True(t, errors.As(err, &field), "%s: %v", what, err)
		assert.Equal(t, x.field, field.Field, what)
		assert.NotContains(t, err.Error(), "refresh", "%s: the refusal quotes no value", what)
	}
}

func TestSecretRequestCheckReplace_RefusesTheHeldSealedBytesWithAChangedBoundField(t *testing.T) {
	_, key := pair(t)
	stored, err := machineapi.SealSecret(key, "garam", "llm", oauthRequest(), []byte("refresh"), []byte("client"))
	require.NoError(t, err)
	require.NoError(t, stored.CheckReplace("garam", "llm", stored), "the same secret again")
	reordered := stored.Clone()
	reordered.Hosts = []string{"a.example.test", "b.example.test"}
	require.NoError(t, reordered.CheckReplace("garam", "llm", stored), "the same hosts in another order")

	fewer := stored.Clone()
	fewer.Hosts = fewer.Hosts[:1]
	var field *machineapi.FieldError
	require.True(t, errors.As(fewer.CheckReplace("garam", "llm", stored), &field))
	assert.Equal(t, "sealed", field.Field)

	resealed, err := machineapi.SealSecret(key, "garam", "llm", fewer, []byte("refresh"), nil)
	require.NoError(t, err)
	resealed.OAuthRefresh.SealedClientSecret = stored.OAuthRefresh.SealedClientSecret
	require.True(t, errors.As(resealed.CheckReplace("garam", "llm", stored), &field), "a new value with the held client secret")
	assert.Equal(t, "oauthRefresh.sealedClientSecret", field.Field)

	both, err := machineapi.SealSecret(key, "garam", "llm", fewer, []byte("refresh"), []byte("client"))
	require.NoError(t, err)
	assert.NoError(t, both.CheckReplace("garam", "llm", stored), "a new seal of both")
}

func TestSecretRequestCheckKey_RefusesAKeyTheServerHoldsNot(t *testing.T) {
	_, held := pair(t)
	_, rotated := pair(t)
	_, gone := pair(t)
	for _, k := range []machineapi.GatewayKey{held, rotated} {
		r, err := machineapi.SealSecret(k, "garam", "llm", oauthRequest(), []byte("v"), []byte("c"))
		require.NoError(t, err)
		assert.NoError(t, r.CheckKey([]machineapi.GatewayKey{held, rotated}), "either of two keys, as during a rotation")
	}
	r, err := machineapi.SealSecret(gone, "garam", "llm", oauthRequest(), []byte("v"), []byte("c"))
	require.NoError(t, err)
	var field *machineapi.FieldError
	require.True(t, errors.As(r.CheckKey([]machineapi.GatewayKey{held, rotated}), &field))
	assert.Equal(t, "keyId", field.Field)
	assert.Error(t, r.CheckKey(nil), "a server that holds no key")
}

func TestSecretRequestAnswer_HoldsNoSealedBytesAndSharesNoMemory(t *testing.T) {
	_, key := pair(t)
	r, err := machineapi.SealSecret(key, "garam", "llm", oauthRequest(), []byte("v"), []byte("c"))
	require.NoError(t, err)
	a := r.Answer("n")
	assert.Equal(t, key.ID, a.KeyID)
	assert.Equal(t, machineapi.Redacted, a.OAuthRefresh.SealedClientSecret)
	assert.NotEqual(t, machineapi.Redacted, r.OAuthRefresh.SealedClientSecret, "the request itself is not changed")
	a.Hosts[0] = "changed"
	assert.Equal(t, "b.example.test", r.Hosts[0])
	assert.Equal(t, machineapi.ProviderFixed, machineapi.SecretRequest{}.Answer("n").Provider, "a secret put without a provider is answered fixed")
}

// infoOf returns f's info under label, failing t where f has none.
func infoOf(t *testing.T, f sealed.Fields, label string) []byte {
	t.Helper()
	info, err := f.Info(label)
	require.NoError(t, err)
	return info
}

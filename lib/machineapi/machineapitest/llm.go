package machineapitest

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// LLMSecrets checks a secret of the llm provider (spec release 10, MA-64): a PUT of one sealed with
// its llm takes it, and a read answers its llm as it was put, never its value or its sealed bytes;
// the same secret again answers 200; and each llm the gateway could not serve is 422 invalid naming
// its field, and changes nothing. What the gateway does with it is the implementation's to test.
func LLMSecrets(t *testing.T, c Config) {
	c = c.check(t)
	require.NotNil(t, c.CallerCert, "Config.CallerCert names the caller a value is sealed for")
	ctx := t.Context()
	caller := c.CallerCert.Subject.CommonName
	keys, err := c.Caller.GatewayKeys(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, keys, "the server holds a gateway key: lib/machineapi/conformance.md")
	name := unique("secret-llm")
	t.Cleanup(func() { _ = c.Caller.DeleteSecret(context.Background(), name) })

	value := SecretMarker + "llm-key"
	llm := func() machineapi.SecretRequest {
		return machineapi.SecretRequest{Hosts: []string{"api.conformance.example"}, Provider: machineapi.ProviderLLM,
			LLM: &machineapi.LLM{Provider: machineapi.LLMAnthropic, AllowedModels: []string{"model-a", "model-b"},
				Limits: &machineapi.LLMLimits{RequestsPerMinute: 30, TokensPerDay: 100000}}}
	}
	put, err := machineapi.SealSecret(keys[0], caller, name, llm(), []byte(value), nil)
	require.NoError(t, err)
	s, created, err := c.Caller.PutSecret(ctx, name, put)
	require.NoError(t, err)
	assert.True(t, created, "a new secret answers 201")
	want := machineapi.Secret{Name: name, Hosts: put.Hosts, KeyID: keys[0].ID, Provider: machineapi.ProviderLLM, LLM: llm().LLM}
	assert.Equal(t, want, s)
	_, created, err = c.Caller.PutSecret(ctx, name, put)
	require.NoError(t, err)
	assert.False(t, created, "the same secret again answers 200")

	for what, k := range map[string]struct {
		field  string
		change func(*machineapi.SecretRequest)
	}{
		"no llm":                    {"llm", func(r *machineapi.SecretRequest) { r.LLM = nil }},
		"two hosts":                 {"hosts", func(r *machineapi.SecretRequest) { r.Hosts = append(r.Hosts, "other.conformance.example") }},
		"a wildcard host":           {"hosts", func(r *machineapi.SecretRequest) { r.Hosts = []string{"*.conformance.example"} }},
		"the body opt-in":           {"body", func(r *machineapi.SecretRequest) { r.Body = true }},
		"another model API":         {"llm.provider", func(r *machineapi.SecretRequest) { r.LLM.Provider = "gemini" }},
		"no model":                  {"llm.allowedModels", func(r *machineapi.SecretRequest) { r.LLM.AllowedModels = nil }},
		"a model twice":             {"llm.allowedModels[1]", func(r *machineapi.SecretRequest) { r.LLM.AllowedModels = []string{"model-a", "model-a"} }},
		"a model with a space":      {"llm.allowedModels[0]", func(r *machineapi.SecretRequest) { r.LLM.AllowedModels = []string{"model a"} }},
		"a negative rate":           {"llm.limits.requestsPerMinute", func(r *machineapi.SecretRequest) { r.LLM.Limits.RequestsPerMinute = -1 }},
		"a negative token limit":    {"llm.limits.tokensPerDay", func(r *machineapi.SecretRequest) { r.LLM.Limits.TokensPerDay = -1 }},
		"an llm for a fixed secret": {"llm", func(r *machineapi.SecretRequest) { r.Provider = "" }},
	} {
		r := llm()
		k.change(&r)
		bad, err := machineapi.SealSecret(keys[0], caller, name, r, []byte(value), nil)
		require.NoError(t, err)
		_, _, err = c.Caller.PutSecret(ctx, name, bad)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, what)
		var e *machineapi.Error
		if assert.ErrorAs(t, err, &e) {
			assert.Contains(t, e.Message, k.field, "the refusal of %s names the field", what)
		}
	}
	got, err := c.Caller.Secret(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, want, got, "no refused PUT changed the secret")
}

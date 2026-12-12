package gateway_test

import (
	"context"
	"crypto/ecdh"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// sealedFixture is secretFixture whose table the test sets: the gateway trusts the echo
// destination at api.github.com and holds gatewayKey.
func sealedFixture(t *testing.T) (*fixture, func() int32) {
	f, hits := secretFixture(t, []string{"api.github.com"}, secret{Value: value})
	return f, hits.Load
}

// ghRequest is a request that needs the github secret.
func ghRequest(t *testing.T) *http.Request {
	return newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
}

// withGitHub returns secretTable's table whose github secret is gh: a secret sealed for other
// fields, or to another key, than the table gives it.
func withGitHub(gh egressapi.Secret) egressapi.Table {
	t := secretTable([]string{"api.github.com"}, secret{Value: value})
	t.Secrets[0] = gh
	return t
}

// A sealed value opens only with the key its keyId names and the fields it was sealed with
// (ADR 0104 items 2 and 6): a seal moved to another caller's secret, another name, other hosts or
// another opt-in, or given another key's ID, is a secret the gateway lacks. The request that needs
// it is refused with 503 naming the secret, is not forwarded, and nothing logs the value.
func TestGateway_LacksASealedValueThatDoesNotOpenWithItsKeyAndFields(t *testing.T) {
	other := newKey()
	moved := func(ref egressapi.SecretRef, hosts []string, s secret) egressapi.Secret {
		sealedFor := s.seal(ref, hosts...)
		gh := secret{Body: s.Body, Query: s.Query}.seal(github, "api.github.com")
		gh.Sealed, gh.KeyID = sealedFor.Sealed, sealedFor.KeyID
		return gh
	}
	tests := []struct {
		name   string
		gh     egressapi.Secret
		reason string
	}{
		{"sealed for another caller", moved(egressapi.SecretRef{Caller: "bob", Name: "github"}, []string{"api.github.com"}, secret{Value: value}), "does not open"},
		{"sealed for another secret", moved(egressapi.SecretRef{Caller: "alice", Name: "gitlab"}, []string{"api.github.com"}, secret{Value: value}), "does not open"},
		{"sealed for another host list", moved(github, []string{"api.github.com", "evil.example.com"}, secret{Value: value}), "does not open"},
		{"sealed without the body opt-in", func() egressapi.Secret {
			gh := moved(github, []string{"api.github.com"}, secret{Value: value})
			gh.Body = true
			return gh
		}(), "does not open"},
		{"sealed to a key the gateway does not hold", secret{Value: value, Key: other}.seal(github, "api.github.com"), "holds no key " + keyID(other)},
		{"sealed to the gateway's key under another key's ID", func() egressapi.Secret {
			gh := secret{Value: value}.seal(github, "api.github.com")
			gh.KeyID = keyID(other)
			return gh
		}(), "holds no key " + keyID(other)},
		{"sealed to another key under the gateway's key's ID", func() egressapi.Secret {
			gh := secret{Value: value, Key: other}.seal(github, "api.github.com")
			gh.KeyID = keyID(gatewayKey)
			return gh
		}(), "does not open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, hits := sealedFixture(t)
			cl := f.client()
			status, got, _ := do(t, cl, ghRequest(t))
			require.Equal(t, http.StatusOK, status, "control: the secret sealed for its own fields opens")
			require.Equal(t, "Bearer "+value, got.Header.Get("Authorization"))

			require.NoError(t, f.gw.SetTable(withGitHub(tt.gh)), "a seal that does not open does not refuse the table")
			status, _, answer := do(t, cl, ghRequest(t))
			assert.Equal(t, http.StatusServiceUnavailable, status, answer)
			assert.Contains(t, answer, "lacks the value of the secret alice/github")
			assert.Contains(t, answer, tt.reason)
			assert.EqualValues(t, 1, hits(), "the refused request is not forwarded")
			lacks := f.waitLine("egress lacks a secret's value")
			assert.Equal(t, "alice/github", lacks["secret"])
			assert.Contains(t, lacks["reason"], tt.reason)
		})
	}
}

// Rotation (ADR 0104 item 4): the gateway reads its keys at each table, so a key placed beside the
// old one opens what is sealed to it with no restart, both open while both are held, and a value
// sealed to a key taken away is one the gateway lacks.
func TestGateway_OpensValuesSealedToEitherOfTwoKeysAndLacksOneWhoseKeyIsTakenAway(t *testing.T) {
	f, hits := sealedFixture(t)
	cl := f.client()
	next := newKey()

	tbl := secretTable([]string{"api.github.com"}, secret{Value: value, Key: next})
	require.NoError(t, f.gw.SetTable(tbl))
	status, _, answer := do(t, cl, ghRequest(t))
	require.Equal(t, http.StatusServiceUnavailable, status, "control: a key not yet placed opens nothing")
	assert.Contains(t, answer, "holds no key "+keyID(next))

	f.setKeys(gatewayKey, next)
	tbl.Secrets[1] = secret{Value: marker + "other"}.seal(other, "other.example.com") // sealed to the old key
	require.NoError(t, f.gw.SetTable(tbl))
	status, got, answer := do(t, cl, ghRequest(t))
	require.Equal(t, http.StatusOK, status, answer)
	assert.Equal(t, "Bearer "+value, got.Header.Get("Authorization"), "the value sealed to the new key opens")
	assert.Empty(t, linesOf(f, "egress lacks a secret's value", "alice/other"), "the value sealed to the old key opens beside it")

	f.setKeys(next)
	require.NoError(t, f.gw.SetTable(tbl))
	status, _, _ = do(t, cl, ghRequest(t))
	assert.Equal(t, http.StatusOK, status, "the value sealed to the key kept still opens")
	assert.NotEmpty(t, linesOf(f, "egress lacks a secret's value", "alice/other"), "the value sealed to the key taken away does not")
	assert.EqualValues(t, 2, hits())
}

// linesOf returns the log lines of msg that name secret.
func linesOf(f *fixture, msg, secret string) []map[string]any {
	var out []map[string]any
	for _, l := range f.log.lines(f.t) {
		if l["msg"] == msg && l["secret"] == secret {
			out = append(out, l)
		}
	}
	return out
}

// A table that no longer binds a secret, as after its Machine stops, leaves the gateway nothing of
// its value: the placeholder goes on as text, and no request carries the value (ADR 0104 item 8).
func TestGateway_HoldsNoValueOfASecretTheTableNoLongerBinds(t *testing.T) {
	f, _ := sealedFixture(t)
	cl := f.client()
	status, got, _ := do(t, cl, ghRequest(t))
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "Bearer "+value, got.Header.Get("Authorization"))

	tbl := secretTable([]string{"api.github.com"}, secret{Value: value})
	tbl.Workspaces[0].Bindings = tbl.Workspaces[0].Bindings[1:]
	tbl.Secrets = tbl.Secrets[1:]
	require.NoError(t, f.gw.SetTable(tbl))
	status, got, _ = do(t, cl, ghRequest(t))
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer GH_TOKEN", got.Header.Get("Authorization"), "the gateway holds no value to put in")
}

// The control API's GET of the keys answers each key the gateway reads by ID and public key, in
// ID order, read at the GET so a key placed is listed with no restart, and a refused key file is
// logged by its error, which names its path alone.
func TestControl_AnswersTheGatewaysKeysAndLogsARefusedKeyFile(t *testing.T) {
	f := newFixture(t)
	c, _ := control(t, f.gw)
	ctx := context.Background()
	next := newKey()

	got, err := c.Keys(ctx)
	require.NoError(t, err)
	assert.Equal(t, []egressapi.Key{{ID: keyID(gatewayKey), PublicKey: gatewayKey.PublicKey().Bytes()}}, got)

	f.setKeys(gatewayKey, next)
	f.mu.Lock()
	f.keyErrs = []error{errors.New("/etc/mvm-egress/keys/old.pem: mode 0644 lets others read it")}
	f.mu.Unlock()
	got, err = c.Keys(ctx)
	require.NoError(t, err)
	want := []egressapi.Key{{ID: keyID(gatewayKey), PublicKey: gatewayKey.PublicKey().Bytes()}, {ID: keyID(next), PublicKey: next.PublicKey().Bytes()}}
	if want[0].ID > want[1].ID {
		want[0], want[1] = want[1], want[0]
	}
	assert.Equal(t, want, got)
	refused := f.waitLine("egress refused a key")
	assert.True(t, strings.HasPrefix(refused["err"].(string), "/etc/mvm-egress/keys/old.pem"))
	for _, k := range []*ecdh.PrivateKey{gatewayKey, next} {
		assert.NotContains(t, f.log.String(), string(k.Bytes()))
	}
}

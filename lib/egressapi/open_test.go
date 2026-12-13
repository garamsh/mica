package egressapi_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// keyID and sealedForm are a key ID and a sealed value of the right form, for a table that is
// checked and not opened, or opened by opens.
var (
	keyID      = strings.Repeat("ab", 32)
	sealedForm = base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+1))
)

// opens is an Opener that opens every secret to value and clientSecret, as a gateway holding its
// key would.
func opens(value, clientSecret string) egressapi.Opener {
	return func(egressapi.Secret) ([]byte, []byte, error) { return []byte(value), []byte(clientSecret), nil }
}

// opener is the Opener of a gateway that holds priv: it opens a secret's value and client secret
// with the secret's own fields.
func opener(priv *ecdh.PrivateKey) egressapi.Opener {
	return func(s egressapi.Secret) ([]byte, []byte, error) {
		if s.KeyID != sealed.KeyID(priv.PublicKey().Bytes()) {
			return nil, nil, errors.New("the gateway holds no key " + s.KeyID)
		}
		info, err := s.Fields().Info(sealed.ValueLabel)
		if err != nil {
			return nil, nil, err
		}
		v, err := sealed.Open(priv, info, s.Sealed)
		if err != nil {
			return nil, nil, err
		}
		var cs []byte
		if s.OAuth != nil && s.OAuth.SealedClientSecret != "" {
			if info, err = s.Fields().Info(sealed.ClientSecretLabel); err != nil {
				return nil, nil, err
			}
			if cs, err = sealed.Open(priv, info, s.OAuth.SealedClientSecret); err != nil {
				return nil, nil, err
			}
		}
		return v, cs, nil
	}
}

// sealTo seals value for s to pub, and clientSecret too when s has an OAuthRefresh.
func sealTo(t *testing.T, pub []byte, s egressapi.Secret, value, clientSecret string) egressapi.Secret {
	t.Helper()
	var err error
	s.KeyID = sealed.KeyID(pub)
	s.Sealed, err = sealed.Seal(pub, infoOf(t, s.Fields(), sealed.ValueLabel), []byte(value))
	require.NoError(t, err)
	if s.OAuth != nil && clientSecret != "" {
		o := *s.OAuth
		o.SealedClientSecret, err = sealed.Seal(pub, infoOf(t, s.Fields(), sealed.ClientSecretLabel), []byte(clientSecret))
		require.NoError(t, err)
		s.OAuth = &o
	}
	return s
}

func bound(t *testing.T, r egressapi.Rules, src string) egressapi.Bound {
	t.Helper()
	a, ok := r.Lookup(netip.MustParseAddr(src))
	require.True(t, ok)
	require.Len(t, a.Bindings, 1)
	return a.Bindings[0]
}

// A sealed value opens only with the key it was sealed to and the fields it was sealed with, so a
// table whose secret was moved to another caller, another name or other hosts, or changed in any
// other bound field, gives the gateway a secret it lacks, and the requests that need it are
// refused naming it (ADR 0104 items 5 and 6).
func TestRulesOpen_OpensOnlyWithTheKeyAndTheFieldsTheValueWasSealedWith(t *testing.T) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	pub := priv.PublicKey().Bytes()
	ref := egressapi.SecretRef{Caller: "alice", Name: "llm"}
	given := sealTo(t, pub, egressapi.Secret{SecretRef: ref, Hosts: []string{"api.example.com", "*.example.org"}}, "sk-live", "")
	table := func(s egressapi.Secret) egressapi.Table {
		return egressapi.Table{Listen: netip.MustParseAddr("10.88.0.1"),
			Workspaces: []egressapi.Workspace{{ID: "w", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.example.com"},
				Bindings: []egressapi.Binding{{Placeholder: "KEY", Secret: s.SecretRef}}}},
			Secrets: []egressapi.Secret{s}}
	}
	opened := func(s egressapi.Secret) egressapi.Bound {
		r, err := table(s).Check()
		require.NoError(t, err, "a table whose seal does not open still checks: the gateway lacks the one secret")
		return bound(t, r.Open(opener(priv)), "10.88.0.2")
	}
	b := opened(given)
	assert.Equal(t, egressapi.Value("sk-live"), b.Value, "control: the secret as it was sealed")
	assert.Empty(t, b.Lacks)
	reordered := given
	reordered.Hosts = []string{"*.example.org", "api.example.com"}
	assert.Equal(t, egressapi.Value("sk-live"), opened(reordered).Value, "the hosts are bound sorted")

	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	for what, change := range map[string]func(*egressapi.Secret){
		"another caller":   func(s *egressapi.Secret) { s.Caller = "bob" },
		"another name":     func(s *egressapi.Secret) { s.Name = "other" },
		"fewer hosts":      func(s *egressapi.Secret) { s.Hosts = s.Hosts[:1] },
		"another host":     func(s *egressapi.Secret) { s.Hosts = []string{"api.example.com", "evil.example.net"} },
		"the body opt-in":  func(s *egressapi.Secret) { s.Body = true },
		"the query opt-in": func(s *egressapi.Secret) { s.Query = true },
		"an oauth provider sending it to an endpoint of another's": func(s *egressapi.Secret) {
			s.Provider = egressapi.ProviderOAuthRefresh
			s.OAuth = &egressapi.OAuthRefresh{TokenURL: "https://evil.example.net/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone}
		},
		"another key's ID": func(s *egressapi.Secret) { s.KeyID = sealed.KeyID(other.PublicKey().Bytes()) },
		"a seal to another key": func(s *egressapi.Secret) {
			*s = sealTo(t, other.PublicKey().Bytes(), *s, "sk-live", "")
			s.KeyID = sealed.KeyID(pub)
		},
		"no sealed value": func(s *egressapi.Secret) { s.Sealed, s.KeyID = "", "" },
	} {
		s := given
		s.Hosts = append([]string{}, given.Hosts...)
		change(&s)
		b := opened(s)
		assert.Empty(t, b.Value, what)
		assert.NotEmpty(t, b.Lacks, what)
		assert.NotContains(t, fmt.Sprintf("%v %+v %#v %s", b, b, b, b.Lacks), "sk-live", what)
	}

	client := sealTo(t, pub, egressapi.Secret{SecretRef: ref, Hosts: []string{"api.example.com"}, Provider: egressapi.ProviderOAuthRefresh,
		OAuth: &egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthBasic}}, "refresh", "client")
	b = opened(client)
	require.Empty(t, b.Lacks)
	assert.Equal(t, egressapi.Value("client"), b.OAuth.ClientSecret)
	swapped := client
	o := *client.OAuth
	o.SealedClientSecret = client.Sealed
	swapped.OAuth = &o
	assert.NotEmpty(t, opened(swapped).Lacks, "the value's seal does not open as the client secret: their labels differ")
}

func TestRulesOpen_LacksAValueOrClientSecretThatDoesNotCheckAndOpensEachSecretOnce(t *testing.T) {
	fixed := egressapi.SecretRef{Caller: "alice", Name: "fixed"}
	app := egressapi.SecretRef{Caller: "alice", Name: "app"}
	drive := egressapi.SecretRef{Caller: "alice", Name: "drive"}
	table := egressapi.Table{Listen: netip.MustParseAddr("10.88.0.1"),
		Workspaces: []egressapi.Workspace{
			{ID: "a", Source: netip.MustParseAddr("10.88.0.2"), Bindings: []egressapi.Binding{{Placeholder: "A", Secret: fixed}}},
			{ID: "b", Source: netip.MustParseAddr("10.88.0.3"), Bindings: []egressapi.Binding{{Placeholder: "B", Secret: fixed}}},
			{ID: "c", Source: netip.MustParseAddr("10.88.0.4"), Bindings: []egressapi.Binding{{Placeholder: "C", Secret: app}}},
			{ID: "d", Source: netip.MustParseAddr("10.88.0.5"), Bindings: []egressapi.Binding{{Placeholder: "D", Secret: drive}}},
		},
		Secrets: []egressapi.Secret{
			{SecretRef: fixed, Hosts: []string{"api.example.com"}, Sealed: sealedForm, KeyID: keyID},
			{SecretRef: app, Hosts: []string{"api.github.com"}, Sealed: sealedForm, KeyID: keyID, Provider: egressapi.ProviderGitHubApp,
				GitHubApp: &egressapi.GitHubApp{AppID: 1, InstallationID: 2}},
			{SecretRef: drive, Hosts: []string{"api.example.com"}, Sealed: sealedForm, KeyID: keyID, Provider: egressapi.ProviderOAuthRefresh,
				OAuth: &egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthPost, SealedClientSecret: sealedForm}},
		},
	}
	r, err := table.Check()
	require.NoError(t, err)
	pem := "-----BEGIN RSA PRIVATE KEY-----\r\nMIIE\n-----END RSA PRIVATE KEY-----\n"
	calls := map[egressapi.SecretRef]int{}
	values := map[egressapi.SecretRef][2]string{fixed: {pem, ""}, app: {pem, ""}, drive: {"refresh", "client\n"}}
	opened := r.Open(func(s egressapi.Secret) ([]byte, []byte, error) {
		calls[s.SecretRef]++
		v := values[s.SecretRef]
		return []byte(v[0]), []byte(v[1]), nil
	})
	assert.Equal(t, map[egressapi.SecretRef]int{fixed: 1, app: 1, drive: 1}, calls, "each secret is opened once, however many workspaces bind it")
	for _, src := range []string{"10.88.0.2", "10.88.0.3"} {
		b := bound(t, opened, src)
		assert.Empty(t, b.Value, "a line break in a fixed secret's value, which would start another header")
		assert.Contains(t, b.Lacks, "control character")
	}
	assert.Equal(t, egressapi.Value(pem), bound(t, opened, "10.88.0.4").Value, "a GitHub App's key in PEM, with its line breaks")
	d := bound(t, opened, "10.88.0.5")
	assert.Empty(t, d.Value, "a client secret with a line break")
	assert.Contains(t, d.Lacks, "client secret")
	assert.Empty(t, d.OAuth.ClientSecret)
	assert.Empty(t, bound(t, r, "10.88.0.4").Value, "the rules opened are a copy: r holds no value")
}

func TestCheckValue_RefusesWhatAHeaderCannotCarry(t *testing.T) {
	// U+0085 is a C1 control, which UTF-8 writes as two bytes a header value carries.
	for _, v := range []string{"tök€n-\U0001F511", "v\tt ", "tok\u0085en", strings.Repeat("v", egressapi.MaxValue)} {
		assert.NoError(t, egressapi.CheckValue(egressapi.ProviderFixed, []byte(v)), "%q", v)
	}
	for what, v := range map[string]string{
		"empty":                    "",
		"above MaxValue":           strings.Repeat("v", egressapi.MaxValue+1),
		"not UTF-8":                "t\xffk",
		"a line break":             "token\r\nX-Injected: 1",
		"a NUL":                    "tok\x00en",
		"a DEL":                    "tok\x7fen",
		"a line feed and no other": "tok\nen",
	} {
		err := egressapi.CheckValue(egressapi.ProviderFixed, []byte(v))
		require.Error(t, err, what)
		if v != "" {
			assert.NotContains(t, err.Error(), v, what)
		}
	}
	assert.NoError(t, egressapi.CheckValue(egressapi.ProviderGitHubApp, []byte("-----BEGIN-----\r\nk\n")), "PEM's line breaks in a GitHub App's key")
	assert.Error(t, egressapi.CheckValue(egressapi.ProviderOAuthRefresh, []byte("r\n")), "but in no other provider's value")
	assert.Error(t, egressapi.CheckValue(egressapi.ProviderGitHubApp, []byte("k\x00")))
	assert.NoError(t, egressapi.CheckClientSecret([]byte("s3cret")))
	for _, v := range []string{"", "s\n", "s\t", "s\xff", strings.Repeat("s", egressapi.MaxValue+1)} {
		assert.Error(t, egressapi.CheckClientSecret([]byte(v)), "%q", v)
	}
}

// infoOf returns f's info under label, failing t where f has none.
func infoOf(t *testing.T, f sealed.Fields, label string) []byte {
	t.Helper()
	info, err := f.Info(label)
	require.NoError(t, err)
	return info
}

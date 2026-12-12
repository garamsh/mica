package egressapi_test

import (
	"encoding/base64"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

func TestParseDestination_TakesTheGatewayHostGrammar(t *testing.T) {
	long := strings.Repeat("a.", 125) + "com" // 253 characters
	tests := []struct {
		host string
		ok   bool
	}{
		{"api.example.com", true},
		{"api.example.com:8443", true},
		{"*.example.com", true},
		{"*.example.com:22", true},
		{"localhost", true},
		{long, true},
		{"x" + long, false},
		{"API.example.com", false},
		{"api.example.com:0", false},
		{"api.example.com:65536", false},
		{"api.example.com:0443", false},
		{"api.example.com:", false},
		{"*.", false},
		{"*", false},
		{"a.*.example.com", false},
		{"**.example.com", false},
		{"-api.example.com", false},
		{"api..example.com", false},
		{"api.example.com.", false},
		{"10.0.0.1", false},
		{"*.10.0.0.1", false},
		{"[::1]:443", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			_, err := egressapi.ParseDestination(tt.host)
			assert.Equal(t, tt.ok, err == nil, "err: %v", err)
		})
	}
}

func TestDestination_Matches(t *testing.T) {
	tests := []struct {
		dest, host string
		port       uint16
		want       bool
	}{
		{"api.example.com", "api.example.com", 443, true},
		{"api.example.com", "api.example.com", 80, false},
		{"api.example.com", "www.example.com", 443, false},
		{"api.example.com", "API.example.com", 443, false},
		{"git.example.com:22", "git.example.com", 22, true},
		{"git.example.com:22", "git.example.com", 443, false},
		{"*.example.com", "a.example.com", 443, true},
		{"*.example.com", "a.b.example.com", 443, true},
		{"*.example.com", "example.com", 443, false},
		{"*.example.com", "aexample.com", 443, false},
		{"*.example.com", ".example.com", 443, false},
		{"*.example.com", "a..example.com", 443, false},
		{"*.example.com", "a b.example.com", 443, false},
		{"*.example.com", "evil.com/.example.com", 443, false},
	}
	for _, tt := range tests {
		t.Run(tt.dest+" "+tt.host, func(t *testing.T) {
			d, err := egressapi.ParseDestination(tt.dest)
			require.NoError(t, err)
			assert.Equal(t, tt.want, d.Matches(tt.host, tt.port))
		})
	}
}

func validTable() egressapi.Table {
	return egressapi.Table{
		Listen:    netip.MustParseAddr("10.88.0.1"),
		Forbidden: []netip.Prefix{netip.MustParsePrefix("10.88.0.0/16"), netip.MustParsePrefix("fd00::/8")},
		Workspaces: []egressapi.Workspace{
			{ID: "0123456789abcdef", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.example.com", "*.github.com:22"},
				Bindings: []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: egressapi.SecretRef{Caller: "alice", Name: "github"}}}},
			{ID: "fedcba9876543210", Source: netip.MustParseAddr("10.88.0.3")},
		},
		Secrets: []egressapi.Secret{{SecretRef: egressapi.SecretRef{Caller: "alice", Name: "github"}, Hosts: []string{"api.github.com"}}},
	}
}

func TestTable_CheckReturnsTheRulesOfAValidTable(t *testing.T) {
	r, err := validTable().Check()
	require.NoError(t, err)
	assert.Equal(t, netip.MustParseAddr("10.88.0.1"), r.Listen())
	assert.Equal(t, validTable().Forbidden, r.Forbidden())
	assert.Equal(t, 2, r.Workspaces())

	a, ok := r.Lookup(netip.MustParseAddr("10.88.0.2"))
	require.True(t, ok)
	assert.Equal(t, "0123456789abcdef", a.ID)
	assert.True(t, a.Permits("api.example.com", 443))
	assert.True(t, a.Permits("x.github.com", 22))
	assert.False(t, a.Permits("x.github.com", 443))

	b, ok := r.Lookup(netip.MustParseAddr("10.88.0.3"))
	require.True(t, ok)
	assert.False(t, b.Permits("api.example.com", 443), "a workspace with no hosts reaches none")

	_, ok = r.Lookup(netip.MustParseAddr("10.88.0.4"))
	assert.False(t, ok)
}

func TestTable_CheckRefusesATableWhole(t *testing.T) {
	tests := []struct {
		name   string
		change func(*egressapi.Table)
	}{
		{"no listen address", func(t *egressapi.Table) { t.Listen = netip.Addr{} }},
		{"an IPv6 listen address", func(t *egressapi.Table) { t.Listen = netip.MustParseAddr("fd00::1") }},
		{"an unspecified listen address", func(t *egressapi.Table) { t.Listen = netip.IPv4Unspecified() }},
		{"a multicast listen address", func(t *egressapi.Table) { t.Listen = netip.MustParseAddr("224.0.0.1") }},
		{"the broadcast listen address", func(t *egressapi.Table) { t.Listen = netip.MustParseAddr("255.255.255.255") }},
		{"an unmasked prefix", func(t *egressapi.Table) { t.Forbidden[0] = netip.MustParsePrefix("10.88.0.1/16") }},
		{"an invalid prefix", func(t *egressapi.Table) { t.Forbidden[0] = netip.Prefix{} }},
		{"an id that is no label", func(t *egressapi.Table) { t.Workspaces[1].ID = "Not a label" }},
		{"an empty id", func(t *egressapi.Table) { t.Workspaces[1].ID = "" }},
		{"two workspaces of one id", func(t *egressapi.Table) { t.Workspaces[1].ID = t.Workspaces[0].ID }},
		{"two workspaces of one source", func(t *egressapi.Table) { t.Workspaces[1].Source = t.Workspaces[0].Source }},
		{"no source", func(t *egressapi.Table) { t.Workspaces[1].Source = netip.Addr{} }},
		{"an unspecified source", func(t *egressapi.Table) { t.Workspaces[1].Source = netip.IPv6Unspecified() }},
		{"a multicast source", func(t *egressapi.Table) { t.Workspaces[1].Source = netip.MustParseAddr("ff02::1") }},
		{"a source mapped into IPv6", func(t *egressapi.Table) { t.Workspaces[1].Source = netip.MustParseAddr("::ffff:10.88.0.3") }},
		{"a source with a zone", func(t *egressapi.Table) { t.Workspaces[1].Source = netip.MustParseAddr("fe80::1%eth0") }},
		{"a host that is no destination", func(t *egressapi.Table) { t.Workspaces[1].Hosts = []string{"api.example.com", "10.0.0.1"} }},
		{"a secret whose caller is no label", func(t *egressapi.Table) { t.Secrets[0].Caller = "Alice" }},
		{"a secret whose name is no label", func(t *egressapi.Table) { t.Secrets[0].Name = "git hub" }},
		{"a secret named twice", func(t *egressapi.Table) { t.Secrets = append(t.Secrets, t.Secrets[0]) }},
		{"a secret with no host", func(t *egressapi.Table) { t.Secrets[0].Hosts = nil }},
		{"a secret host that is no destination", func(t *egressapi.Table) { t.Secrets[0].Hosts = []string{"api.github.com:0"} }},
		{"a sealed value that is not base64", func(t *egressapi.Table) { t.Secrets[0].Sealed, t.Secrets[0].KeyID = "not base64!", keyID }},
		{"a sealed value too short for a seal", func(t *egressapi.Table) {
			t.Secrets[0].Sealed, t.Secrets[0].KeyID = base64.StdEncoding.EncodeToString(make([]byte, 48)), keyID
		}},
		{"a sealed value above MaxValue", func(t *egressapi.Table) {
			t.Secrets[0].Sealed, t.Secrets[0].KeyID = base64.StdEncoding.EncodeToString(make([]byte, 48+egressapi.MaxValue+1)), keyID
		}},
		{"a sealed value with no keyId", func(t *egressapi.Table) { t.Secrets[0].Sealed = sealedForm }},
		{"a sealed value whose keyId is in upper case", func(t *egressapi.Table) { t.Secrets[0].Sealed, t.Secrets[0].KeyID = sealedForm, strings.ToUpper(keyID) }},
		{"a provider the gateway does not know", func(t *egressapi.Table) { t.Secrets[0].Provider = "oauth" }},
		{"a fixed secret that names a githubApp", func(t *egressapi.Table) {
			t.Secrets[0].GitHubApp = &egressapi.GitHubApp{AppID: 1, InstallationID: 2}
		}},
		{"a githubApp secret that names no githubApp", func(t *egressapi.Table) { t.Secrets[0].Provider = egressapi.ProviderGitHubApp }},
		{"a githubApp with no app id", func(t *egressapi.Table) { app(t, egressapi.GitHubApp{InstallationID: 2}) }},
		{"a githubApp with a negative installation id", func(t *egressapi.Table) { app(t, egressapi.GitHubApp{AppID: 1, InstallationID: -2}) }},
		{"a githubApp whose api is http", func(t *egressapi.Table) {
			app(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: "http://api.github.com"})
		}},
		{"a githubApp whose api has a user", func(t *egressapi.Table) {
			app(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: "https://u:p@api.github.com"})
		}},
		{"a githubApp whose api has a query", func(t *egressapi.Table) {
			app(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: "https://api.github.com/?x=1"})
		}},
		{"a githubApp whose api has no host", func(t *egressapi.Table) {
			app(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: "https:///api"})
		}},
		{"a fixed secret that names an oauthRefresh", func(t *egressapi.Table) { t.Secrets[0].OAuth = &egressapi.OAuthRefresh{} }},
		{"a githubApp secret that names an oauthRefresh", func(t *egressapi.Table) {
			app(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2})
			t.Secrets[0].OAuth = &egressapi.OAuthRefresh{}
		}},
		{"an oauthRefresh secret that names a githubApp", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone})
			t.Secrets[0].GitHubApp = &egressapi.GitHubApp{AppID: 1, InstallationID: 2}
		}},
		{"an oauthRefresh secret that names no oauthRefresh", func(t *egressapi.Table) { t.Secrets[0].Provider = egressapi.ProviderOAuthRefresh }},
		{"an oauthRefresh whose tokenUrl is http", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "http://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone})
		}},
		{"an oauthRefresh whose tokenUrl has a user", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://u:p@idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone})
		}},
		{"an oauthRefresh whose tokenUrl has a query", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token?x=1", ClientID: "c", ClientAuth: egressapi.ClientAuthNone})
		}},
		{"an oauthRefresh with no clientId", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientAuth: egressapi.ClientAuthNone})
		}},
		{"an oauthRefresh with no clientAuth", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", SealedClientSecret: sealedForm})
		}},
		{"an oauthRefresh whose clientAuth is unknown", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: "private_key_jwt"})
		}},
		{"an oauthRefresh that authenticates by secret and has none", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthBasic})
		}},
		{"a public oauthRefresh client that has a secret", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone, SealedClientSecret: sealedForm})
		}},
		{"an oauthRefresh sealedClientSecret that is not base64", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthPost, SealedClientSecret: "s\n"})
		}},
		{"an oauthRefresh scope with a quote", func(t *egressapi.Table) {
			oauth(t, egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "c", ClientAuth: egressapi.ClientAuthNone, Scope: `a"b`})
		}},
		{"a binding to a secret the table does not hold", func(t *egressapi.Table) {
			t.Workspaces[0].Bindings[0].Secret.Caller = "bob"
		}},
		{"an empty placeholder", func(t *egressapi.Table) { t.Workspaces[0].Bindings[0].Placeholder = "" }},
		{"a placeholder with a space", func(t *egressapi.Table) { t.Workspaces[0].Bindings[0].Placeholder = "GH TOKEN" }},
		{"a placeholder above MaxPlaceholder", func(t *egressapi.Table) {
			t.Workspaces[0].Bindings[0].Placeholder = strings.Repeat("x", egressapi.MaxPlaceholder+1)
		}},
		{"a placeholder that holds another", func(t *egressapi.Table) {
			t.Workspaces[0].Bindings = append(t.Workspaces[0].Bindings,
				egressapi.Binding{Placeholder: "MY_GH_TOKEN_2", Secret: t.Workspaces[0].Bindings[0].Secret})
		}},
		{"more bindings than MaxBindings", func(t *egressapi.Table) {
			for i := range egressapi.MaxBindings {
				t.Workspaces[1].Bindings = append(t.Workspaces[1].Bindings,
					egressapi.Binding{Placeholder: fmt.Sprintf("P%03d", i), Secret: t.Secrets[0].SecretRef})
			}
			t.Workspaces[1].Bindings = append(t.Workspaces[1].Bindings,
				egressapi.Binding{Placeholder: "LAST", Secret: t.Secrets[0].SecretRef})
		}},
		{"more hosts than MaxHosts", func(t *egressapi.Table) {
			t.Workspaces[1].Hosts = make([]string, egressapi.MaxHosts+1)
			for i := range t.Workspaces[1].Hosts {
				t.Workspaces[1].Hosts[i] = "api.example.com"
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validTable().Check()
			require.NoError(t, err, "control: the table before the change checks")
			table := validTable()
			tt.change(&table)
			_, err = table.Check()
			assert.Error(t, err)
		})
	}
}

func TestTable_CheckInterceptsWhatTheWorkspaceAndASecretItBindsBothAllow(t *testing.T) {
	alice := egressapi.SecretRef{Caller: "alice", Name: "tokens"}
	unbound := egressapi.SecretRef{Caller: "alice", Name: "unbound"}
	table := egressapi.Table{
		Listen: netip.MustParseAddr("10.88.0.1"),
		Workspaces: []egressapi.Workspace{
			{ID: "bound", Source: netip.MustParseAddr("10.88.0.2"),
				Hosts:    []string{"api.example.com", "*.github.com", "*.example.org", "git.example.net:22", "www.example.com", "plain.example.net"},
				Bindings: []egressapi.Binding{{Placeholder: "TOKEN", Secret: alice}}},
			{ID: "unbinding", Source: netip.MustParseAddr("10.88.0.3"), Hosts: []string{"plain.example.net"}},
		},
		Secrets: []egressapi.Secret{
			{SecretRef: alice, Hosts: []string{"api.example.com", "api.github.com", "*.a.example.org", "git.example.net", "*.www.example.com"}},
			{SecretRef: unbound, Hosts: []string{"plain.example.net"}},
		},
	}
	r, err := table.Check()
	require.NoError(t, err)

	a, ok := r.Lookup(netip.MustParseAddr("10.88.0.2"))
	require.True(t, ok)
	var got []string
	for _, d := range a.Intercepted {
		got = append(got, d.String())
	}
	assert.ElementsMatch(t, []string{"api.example.com:443", "api.github.com:443", "*.a.example.org:443"}, got,
		"an exact name both allow, an exact name below a wildcard, and the narrower of two wildcards; "+
			"not a name on another port, a name and the wildcard below it, or a host only an unbound secret allows")
	assert.True(t, a.Intercepts("x.a.example.org", 443))
	assert.False(t, a.Intercepts("b.example.org", 443))
	assert.True(t, a.Permits("b.example.org", 443), "control: the workspace reaches the host it does not intercept")
	assert.True(t, a.Permits("git.example.net", 22), "control: the workspace reaches git.example.net:22, which the secret names only on 443")

	b, ok := r.Lookup(netip.MustParseAddr("10.88.0.3"))
	require.True(t, ok)
	assert.Empty(t, b.Intercepted, "a workspace that binds no secret has nothing intercepted")
	assert.True(t, b.Permits("plain.example.net", 443))
}

func TestTable_CheckCarriesEachBindingWithItsSecret(t *testing.T) {
	gh := egressapi.SecretRef{Caller: "alice", Name: "github"}
	table := egressapi.Table{
		Listen: netip.MustParseAddr("10.88.0.1"),
		Workspaces: []egressapi.Workspace{{ID: "bound", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.github.com"},
			Bindings: []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: gh}}}},
		Secrets: []egressapi.Secret{{SecretRef: gh, Hosts: []string{"api.github.com"}, Sealed: sealedForm, KeyID: keyID, Query: true}},
	}
	r, err := table.Check()
	require.NoError(t, err)
	a, _ := r.Lookup(netip.MustParseAddr("10.88.0.2"))
	require.Len(t, a.Bindings, 1)
	assert.Empty(t, a.Bindings[0].Value, "the rules of a table hold no value until they are opened")
	value := "v\tt " + strings.Repeat("v", egressapi.MaxValue-4)
	a, _ = r.Open(opens(value, "")).Lookup(netip.MustParseAddr("10.88.0.2"))
	b := a.Bindings[0]
	assert.Equal(t, "GH_TOKEN", b.Placeholder)
	assert.Equal(t, gh, b.Secret)
	assert.Equal(t, egressapi.Value(value), b.Value, "a value of MaxValue bytes with a tab and a space")
	assert.Empty(t, b.Lacks)
	assert.True(t, b.Query)
	assert.False(t, b.Body, "the body is off unless the secret turns it on")
	assert.True(t, b.Allows("api.github.com", 443))
	assert.False(t, b.Allows("api.github.com", 80))
	assert.Equal(t, "alice/github", b.Secret.String())
}

func TestValue_PrintsAsSetAndNeverAsItself(t *testing.T) {
	v := egressapi.Value("s3cret")
	b := egressapi.Bound{Placeholder: "P", Value: v}
	for _, s := range []string{fmt.Sprint(v), fmt.Sprintf("%v %s %q %+v %#v %x", v, v, v, v, v, v), fmt.Sprintf("%v %+v %#v", b, b, b)} {
		assert.NotContains(t, s, "s3cret")
	}
	assert.Equal(t, "<set>", v.String())
	assert.Empty(t, egressapi.Value("").String(), "an empty value is one the gateway lacks")
}

// app makes the table's first secret a GitHub App secret of a.
func app(t *egressapi.Table, a egressapi.GitHubApp) {
	t.Secrets[0].Provider, t.Secrets[0].GitHubApp = egressapi.ProviderGitHubApp, &a
}

func TestTable_CheckCarriesAGitHubAppSecretWithItsAPI(t *testing.T) {
	gh := egressapi.SecretRef{Caller: "alice", Name: "app"}
	for api, want := range map[string]string{
		"":                                egressapi.DefaultGitHubAPI,
		"https://ghe.example.com/api/v3/": "https://ghe.example.com/api/v3",
	} {
		table := egressapi.Table{
			Listen: netip.MustParseAddr("10.88.0.1"),
			Workspaces: []egressapi.Workspace{{ID: "bound", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.github.com"},
				Bindings: []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: gh}}}},
			Secrets: []egressapi.Secret{{SecretRef: gh, Hosts: []string{"api.github.com"}, Sealed: sealedForm, KeyID: keyID, Provider: egressapi.ProviderGitHubApp,
				GitHubApp: &egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: api}}},
		}
		r, err := table.Check()
		require.NoError(t, err)
		a, _ := r.Lookup(netip.MustParseAddr("10.88.0.2"))
		require.Len(t, a.Bindings, 1)
		require.NotNil(t, a.Bindings[0].GitHubApp)
		assert.Equal(t, egressapi.GitHubApp{AppID: 1, InstallationID: 2, API: want}, *a.Bindings[0].GitHubApp)
		assert.Equal(t, api, table.Secrets[0].GitHubApp.API, "the table's own secret is not changed")
	}
}

// oauth makes the table's first secret an OAuth refresh secret of o.
func oauth(t *egressapi.Table, o egressapi.OAuthRefresh) {
	t.Secrets[0].Provider, t.Secrets[0].OAuth = egressapi.ProviderOAuthRefresh, &o
}

func TestTable_CheckCarriesAnOAuthRefreshSecretAndPrintsNoClientSecret(t *testing.T) {
	ref := egressapi.SecretRef{Caller: "alice", Name: "drive"}
	for _, auth := range []string{egressapi.ClientAuthBasic, egressapi.ClientAuthPost, egressapi.ClientAuthNone} {
		o := egressapi.OAuthRefresh{TokenURL: "https://idp.example.com/token", ClientID: "client", ClientAuth: auth, Scope: "a b"}
		if auth != egressapi.ClientAuthNone {
			o.SealedClientSecret = sealedForm
		}
		table := egressapi.Table{
			Listen: netip.MustParseAddr("10.88.0.1"),
			Workspaces: []egressapi.Workspace{{ID: "bound", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.example.com"},
				Bindings: []egressapi.Binding{{Placeholder: "DRIVE_TOKEN", Secret: ref}}}},
			Secrets: []egressapi.Secret{{SecretRef: ref, Hosts: []string{"api.example.com"}, Sealed: sealedForm, KeyID: keyID, Provider: egressapi.ProviderOAuthRefresh, OAuth: &o}},
		}
		r, err := table.Check()
		require.NoError(t, err, auth)
		a, _ := r.Open(opens("refresh-token", "cl1ent-s3cret")).Lookup(netip.MustParseAddr("10.88.0.2"))
		require.Len(t, a.Bindings, 1)
		require.NotNil(t, a.Bindings[0].OAuth)
		want := o
		if auth != egressapi.ClientAuthNone {
			want.ClientSecret = "cl1ent-s3cret"
		}
		assert.Equal(t, want, *a.Bindings[0].OAuth)
		assert.Equal(t, egressapi.Value("refresh-token"), a.Bindings[0].Value)
		assert.NotContains(t, fmt.Sprintf("%v %+v %#v", a.Bindings[0].OAuth, *a.Bindings[0].OAuth, a.Bindings[0].OAuth.ClientSecret), "cl1ent-s3cret")
	}
}

func TestTable_CheckKeepsAnLLMBindingApartAndInterceptsNoneOfItsHosts(t *testing.T) {
	claude := egressapi.SecretRef{Caller: "alice", Name: "claude"}
	fixed := egressapi.SecretRef{Caller: "alice", Name: "fixed"}
	llm := egressapi.Secret{SecretRef: claude, Hosts: []string{"api.anthropic.com"}, Sealed: sealedForm, KeyID: keyID, Provider: egressapi.ProviderLLM,
		LLM: &egressapi.LLM{Provider: egressapi.LLMAnthropic, AllowedModels: []string{"m-a"}, Limits: egressapi.LLMLimits{RequestsPerMinute: 5}}}
	table := func(secret egressapi.SecretRef) egressapi.Table {
		return egressapi.Table{
			Listen: netip.MustParseAddr("10.88.0.1"),
			Workspaces: []egressapi.Workspace{{ID: "bound", Source: netip.MustParseAddr("10.88.0.2"), Hosts: []string{"api.anthropic.com"},
				Bindings: []egressapi.Binding{{Placeholder: "LLM_TOKEN", Secret: secret}}}},
			Secrets: []egressapi.Secret{llm, {SecretRef: fixed, Hosts: []string{"api.anthropic.com"}, Sealed: sealedForm, KeyID: keyID}},
		}
	}
	r, err := table(claude).Check()
	require.NoError(t, err)
	a, _ := r.Lookup(netip.MustParseAddr("10.88.0.2"))
	assert.Empty(t, a.Bindings, "an llm binding is put in by the LLM listener alone")
	assert.Empty(t, a.Intercepted, "a CONNECT to an llm secret's host tunnels")
	b, ok := a.LLMBinding("claude")
	require.True(t, ok)
	assert.Equal(t, "LLM_TOKEN", b.Placeholder)
	assert.Equal(t, llm.LLM, b.LLM)
	_, ok = a.LLMBinding("fixed")
	assert.False(t, ok, "a fixed secret is no llm binding")

	r, err = table(fixed).Check()
	require.NoError(t, err)
	a, _ = r.Lookup(netip.MustParseAddr("10.88.0.2"))
	assert.Len(t, a.Bindings, 1, "control: a fixed secret for the same host is bound for substitution")
	assert.True(t, a.Intercepts("api.anthropic.com", 443), "control: and its host is intercepted")
}

func TestTable_CheckRefusesAnLLMSecretTheGatewayCannotServe(t *testing.T) {
	base := func() egressapi.Table {
		t := validTable()
		t.Secrets[0].Sealed, t.Secrets[0].KeyID = sealedForm, keyID
		t.Secrets[0].Provider = egressapi.ProviderLLM
		t.Secrets[0].LLM = &egressapi.LLM{Provider: egressapi.LLMOpenAI, AllowedModels: []string{"m-a", "m-b"}}
		return t
	}
	_, err := base().Check()
	require.NoError(t, err, "control: the llm secret checks")
	for what, change := range map[string]func(*egressapi.Table){
		"no llm":                    func(t *egressapi.Table) { t.Secrets[0].LLM = nil },
		"an llm for a fixed secret": func(t *egressapi.Table) { t.Secrets[0].Provider = "" },
		"two hosts":                 func(t *egressapi.Table) { t.Secrets[0].Hosts = append(t.Secrets[0].Hosts, "b.example.com") },
		"a wildcard host":           func(t *egressapi.Table) { t.Secrets[0].Hosts = []string{"*.github.com"} },
		"the query opt-in":          func(t *egressapi.Table) { t.Secrets[0].Query = true },
		"another model API":         func(t *egressapi.Table) { t.Secrets[0].LLM.Provider = "gemini" },
		"no model":                  func(t *egressapi.Table) { t.Secrets[0].LLM.AllowedModels = nil },
		"a model twice":             func(t *egressapi.Table) { t.Secrets[0].LLM.AllowedModels = []string{"m-a", "m-a"} },
		"a model with a quote":      func(t *egressapi.Table) { t.Secrets[0].LLM.AllowedModels = []string{`m"a`} },
		"a negative limit":          func(t *egressapi.Table) { t.Secrets[0].LLM.Limits.TokensPerDay = -1 },
		"a githubApp too":           func(t *egressapi.Table) { t.Secrets[0].GitHubApp = &egressapi.GitHubApp{AppID: 1, InstallationID: 1} },
	} {
		tb := base()
		change(&tb)
		_, err := tb.Check()
		assert.Error(t, err, what)
	}
}

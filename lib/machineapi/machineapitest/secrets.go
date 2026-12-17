package machineapitest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/sluice/sealed"
)

// SecretMarker begins every secret value GatewaySecrets seals, so an implementation's own test can
// assert that its logs and its store, which no scenario reads, never hold one. They hold no
// plaintext of it in any case, since the value reaches the server sealed; a test that finds the
// marker has found a value the server should never have had.
const SecretMarker = "conformance-secret-value-"

// GatewaySecrets checks the egress gateway's secrets (spec release 4, release 6's opt-ins and
// providers, and release 7's sealed values and gateway keys): the server answers its gateway keys;
// a secret is its caller's own, a PUT of a value sealed to one of those keys creates or replaces
// it, a plaintext value is refused, and no answer, refusal or read of anything of the caller's
// holds its value or its sealed bytes; a PUT that keeps the sealed bytes while it changes a field
// they are sealed with is refused; a Machine's spec keeps the gateway hosts and placeholder
// bindings it is given, binds only secrets its caller has, and keeps its bindings when a secret
// goes.
func GatewaySecrets(t *testing.T, c Config) {
	c = c.check(t)
	require.NotNil(t, c.CallerCert, "Config.CallerCert names the caller a value is sealed for")
	ctx := t.Context()
	caller := c.CallerCert.Subject.CommonName

	keys, err := c.Caller.GatewayKeys(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, keys, "the server holds a gateway key: lib/machineapi/conformance.md")
	for _, k := range keys {
		assert.Equal(t, sealed.KeyID(k.PublicKey), k.ID, "a key's ID is the SHA-256 of its public key")
		assert.Equal(t, sealed.Algorithm, k.Algorithm)
		assert.Len(t, k.PublicKey, 32, "an X25519 public key")
	}
	assert.True(t, slices.IsSortedFunc(keys, func(a, b machineapi.GatewayKey) int { return strings.Compare(a.ID, b.ID) }), "the keys are ordered by ID")
	key := keys[0]

	value, changed := unique(SecretMarker+"a"), unique(SecretMarker+"b")
	name, second, only := unique("secret"), unique("secret"), unique("secret-only")
	for _, cl := range []*machineapi.Client{c.Caller, c.Other} {
		t.Cleanup(func() {
			for _, n := range []string{name, second, only} {
				_ = cl.DeleteSecret(context.Background(), n)
			}
		})
	}
	hosts := []string{"api.conformance.example", "*.conformance.example:8443"}
	clientSecret := SecretMarker + "client-secret"
	pem := SecretMarker + "pem-line"
	app, oauth := unique("secret-app"), unique("secret-oauth")
	t.Cleanup(func() {
		for _, n := range []string{app, oauth} {
			_ = c.Caller.DeleteSecret(context.Background(), n)
		}
	})
	// seals holds every sealed value the scenario put, which no answer may hold either.
	var seals []string
	// seal returns r with v sealed for the caller's secret n, and cs as its client secret.
	seal := func(who, n string, r machineapi.SecretRequest, v, cs string) machineapi.SecretRequest {
		t.Helper()
		var csb []byte
		if cs != "" {
			csb = []byte(cs)
		}
		s, err := machineapi.SealSecret(key, who, n, r, []byte(v), csb)
		require.NoError(t, err)
		seals = append(seals, s.Sealed)
		if s.OAuthRefresh != nil && s.OAuthRefresh.SealedClientSecret != "" {
			seals = append(seals, s.OAuthRefresh.SealedClientSecret)
		}
		return s
	}
	answered := func(n string, hs []string) machineapi.Secret {
		return machineapi.Secret{Name: n, Hosts: hs, KeyID: key.ID, Provider: machineapi.ProviderFixed}
	}
	// leaks fails the test where an answer of the server holds a value the scenario wrote, or the
	// sealed bytes of one.
	leaks := func(answer []byte, what string) {
		t.Helper()
		for _, v := range append([]string{value, changed, clientSecret, pem}, seals...) {
			assert.NotContains(t, string(answer), v, "%s holds a secret's value or its sealed bytes", what)
		}
	}

	first := seal(caller, name, machineapi.SecretRequest{Hosts: hosts}, value, "")
	s, created, err := c.Caller.PutSecret(ctx, name, first)
	require.NoError(t, err)
	assert.True(t, created, "a new secret answers 201")
	assert.Equal(t, answered(name, hosts), s)
	_, created, err = c.Caller.PutSecret(ctx, name, first)
	require.NoError(t, err)
	assert.False(t, created, "the same secret again answers 200")

	// The one mismatch a server can see: the sealed bytes the secret holds, with a field they
	// were sealed with changed (ADR 0104 item 6).
	for what, change := range map[string]func(*machineapi.SecretRequest){
		"fewer hosts":      func(r *machineapi.SecretRequest) { r.Hosts = hosts[:1] },
		"another host":     func(r *machineapi.SecretRequest) { r.Hosts = []string{"elsewhere.conformance.example"} },
		"the body opt-in":  func(r *machineapi.SecretRequest) { r.Body = true },
		"the query opt-in": func(r *machineapi.SecretRequest) { r.Query = true },
		"another provider": func(r *machineapi.SecretRequest) {
			r.Provider = machineapi.ProviderGitHubApp
			r.GitHubApp = &machineapi.GitHubApp{AppID: 1, InstallationID: 2}
		},
		"an oauth provider": func(r *machineapi.SecretRequest) {
			r.Provider = machineapi.ProviderOAuthRefresh
			r.OAuthRefresh = &machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c", ClientAuth: machineapi.ClientAuthNone}
		},
	} {
		r := first.Clone()
		change(&r)
		_, _, err = c.Caller.PutSecret(ctx, name, r)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "the held sealed bytes with "+what)
		leaks([]byte(err.Error()), "the refusal of the held sealed bytes with "+what)
	}
	same := first.Clone()
	same.Hosts = []string{hosts[1], hosts[0]}
	_, _, err = c.Caller.PutSecret(ctx, name, same)
	require.NoError(t, err, "the same hosts in another order are the same fields: the seal binds them sorted")

	s, created, err = c.Caller.PutSecret(ctx, name, seal(caller, name, machineapi.SecretRequest{Hosts: hosts[:1]}, changed, ""))
	require.NoError(t, err, "a new seal with other hosts replaces the secret's")
	assert.False(t, created)
	assert.Equal(t, answered(name, hosts[:1]), s)
	_, _, err = c.Caller.PutSecret(ctx, second, seal(caller, second, machineapi.SecretRequest{Hosts: hosts}, value, ""))
	require.NoError(t, err)
	_, _, err = c.Caller.PutSecret(ctx, only, seal(caller, only, machineapi.SecretRequest{Hosts: hosts}, value, ""))
	require.NoError(t, err)

	got, err := c.Caller.Secret(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, answered(name, hosts[:1]), got, "a read answers the hosts and the key, never the value")
	list, err := c.Caller.Secrets(ctx)
	require.NoError(t, err)
	var mine []machineapi.Secret
	for _, x := range list {
		if x.Name == name || x.Name == second || x.Name == only {
			mine = append(mine, x)
		}
	}
	want := []machineapi.Secret{got, answered(second, hosts), answered(only, hosts)}
	slices.SortFunc(want, func(a, b machineapi.Secret) int { return strings.Compare(a.Name, b.Name) })
	assert.Equal(t, want, mine, "the list answers each secret without its value, ordered by name")
	assert.True(t, slices.IsSortedFunc(list, func(a, b machineapi.Secret) int { return strings.Compare(a.Name, b.Name) }), "the list is ordered by name")

	good := seal(caller, name, machineapi.SecretRequest{Hosts: hosts[:1]}, changed, "")
	raw, err := base64.StdEncoding.DecodeString(good.Sealed)
	require.NoError(t, err)
	// base64url differs from standard base64 only where a 6-bit group is 62 or 63, and a seal's
	// bytes are pseudorandom, so its base64url spelling equals its standard one unless a group
	// happens to be 62 or 63. 0xFB makes the first group 62, so urlRaw always encodes to a
	// base64url value CheckSealed refuses.
	urlRaw := slices.Clone(raw)
	urlRaw[0] = 0xFB
	with := func(change func(*machineapi.SecretRequest)) machineapi.SecretRequest {
		r := good.Clone()
		change(&r)
		return r
	}
	for what, r := range map[string]machineapi.SecretRequest{
		"a plaintext value":         with(func(r *machineapi.SecretRequest) { r.Value = value }),
		"a plaintext value alone":   {Value: value, Hosts: hosts},
		"no sealed value":           with(func(r *machineapi.SecretRequest) { r.Sealed = "" }),
		"a sealed value not base64": with(func(r *machineapi.SecretRequest) { r.Sealed = "not base64!" }),
		"a sealed value base64url":  with(func(r *machineapi.SecretRequest) { r.Sealed = base64.URLEncoding.EncodeToString(urlRaw) }),
		"a sealed value unpadded":   with(func(r *machineapi.SecretRequest) { r.Sealed = base64.RawStdEncoding.EncodeToString(raw) }),
		"a seal of nothing":         with(func(r *machineapi.SecretRequest) { r.Sealed = base64.StdEncoding.EncodeToString(raw[:sealed.Overhead]) }),
		"a seal above 8192 bytes": with(func(r *machineapi.SecretRequest) {
			r.Sealed = base64.StdEncoding.EncodeToString(make([]byte, sealed.Overhead+machineapi.MaxSecretBytes+1))
		}),
		"no key ID":                     with(func(r *machineapi.SecretRequest) { r.KeyID = "" }),
		"a key ID in upper case":        with(func(r *machineapi.SecretRequest) { r.KeyID = strings.ToUpper(key.ID) }),
		"a key ID the server holds not": with(func(r *machineapi.SecretRequest) { r.KeyID = strings.Repeat("0", 64) }),
		"no host":                       with(func(r *machineapi.SecretRequest) { r.Hosts = nil }),
		"an address for a host":         with(func(r *machineapi.SecretRequest) { r.Hosts = []string{"192.0.2.1"} }),
		"an upper-case host":            with(func(r *machineapi.SecretRequest) { r.Hosts = []string{"API.conformance.example"} }),
		"a bare wildcard":               with(func(r *machineapi.SecretRequest) { r.Hosts = []string{"*"} }),
		"port 0":                        with(func(r *machineapi.SecretRequest) { r.Hosts = []string{"api.conformance.example:0"} }),
		"a port with a leading zero":    with(func(r *machineapi.SecretRequest) { r.Hosts = []string{"api.conformance.example:0443"} }),
		"a host named twice":            with(func(r *machineapi.SecretRequest) { r.Hosts = []string{hosts[0], hosts[0]} }),
	} {
		_, _, err = c.Caller.PutSecret(ctx, name, r)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, what)
		leaks([]byte(err.Error()), "the refusal of "+what)
	}
	_, _, err = c.Caller.PutSecret(ctx, "Not_A_Label", good)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "a name that is not a DNS label")
	body := func(fields string) []byte {
		return []byte(`{"sealed":"` + good.Sealed + `","keyId":"` + key.ID + `",` + fields + `}`)
	}
	for what, b := range map[string][]byte{
		"an unknown field":            body(`"hosts":["api.conformance.example"],"conformanceUnknown":1`),
		"a value that is not quoted":  []byte(`{"value":` + value + `,"hosts":["api.conformance.example"]}`),
		"a raw control in the string": []byte(`{"value":"` + value + "\x01" + `","hosts":["api.conformance.example"]}`),
		"a number for the hosts":      body(`"hosts":1`),
		"the value as a field's name": body(`"` + value + `":"","hosts":["api.conformance.example"]`),
	} {
		status, answer := c.send(t, http.MethodPut, "secrets/"+name, b)
		var refusal machineapi.ErrorBody
		require.NoError(t, json.Unmarshal(answer, &refusal), "%s: %s", what, answer)
		assert.Equal(t, http.StatusBadRequest, status, "%s (%s)", what, refusal.Error)
		assert.Equal(t, machineapi.CodeInvalid, refusal.Code, what)
		leaks(answer, "the refusal of "+what)
	}
	status, answer := c.send(t, http.MethodPut, "secrets/"+name, []byte(`{"value":"`+value+`","hosts":["api.conformance.example"]}`))
	assert.Equal(t, http.StatusUnprocessableEntity, status, "a plaintext value, as JSON a caller of release 6 sends: %s", answer)
	leaks(answer, "the refusal of a plaintext value")
	got, err = c.Caller.Secret(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, hosts[:1], got.Hosts, "no refused PUT changed the secret")

	_, err = c.Other.Secret(ctx, name)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "another caller's secret read")
	refused(t, c.Other.DeleteSecret(ctx, name), http.StatusNotFound, machineapi.CodeNotFound, "another caller's secret delete")
	theirs, err := c.Other.Secrets(ctx)
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(theirs, func(x machineapi.Secret) bool { return x.Name == name }), "another caller's list holds no secret of the caller's")
	// The server cannot see which caller a value was sealed for, so the other caller's seal names
	// a caller of its own; only the gateway, which opens it, finds a seal for another.
	_, created, err = c.Other.PutSecret(ctx, name, seal("conformance-other", name, machineapi.SecretRequest{Hosts: hosts}, value, ""))
	require.NoError(t, err)
	assert.True(t, created, "the same name under another caller is another secret")
	got, err = c.Caller.Secret(ctx, name)
	require.NoError(t, err)
	assert.Equal(t, hosts[:1], got.Hosts, "and leaves the caller's as it was")

	spec := c.Spec
	spec.GatewayHosts = []string{"api.conformance.example", "*.conformance.example:8443", "plain.conformance.example"}
	spec.SecretBindings = []machineapi.SecretBinding{{Placeholder: "CONFORMANCE_TOKEN", Secret: name}, {Placeholder: "{{only}}", Secret: only}}
	machine := unique("gateway")
	m := create(t, c.Caller, machine, spec)
	read, err := c.Caller.Machine(ctx, machine)
	require.NoError(t, err)
	for what, x := range map[string]machineapi.Spec{"create": m.Spec, "read": read.Spec} {
		assert.Equal(t, spec.GatewayHosts, x.GatewayHosts, "%s keeps the gateway hosts", what)
		assert.Equal(t, spec.SecretBindings, x.SecretBindings, "%s keeps the bindings, placeholders and names", what)
	}
	_, created, err = c.Caller.CreateMachine(ctx, machine, spec)
	require.NoError(t, err)
	assert.False(t, created, "the same bindings again are the same spec")
	other := spec
	other.SecretBindings = []machineapi.SecretBinding{{Placeholder: "CONFORMANCE_TOKEN", Secret: second}}
	_, _, err = c.Caller.CreateMachine(ctx, machine, other)
	refused(t, err, http.StatusConflict, machineapi.CodeConflict, "other bindings under the same name")

	absent := spec
	absent.SecretBindings = []machineapi.SecretBinding{{Placeholder: "CONFORMANCE_TOKEN", Secret: unique("absent")}}
	theirName := unique("gateway-theirs")
	t.Cleanup(func() { _ = c.Other.DeleteMachine(context.Background(), theirName) })
	_, _, err = c.Caller.CreateMachine(ctx, unique("gateway-absent"), absent)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeSecretNotFound, "a binding of a secret the caller has not")
	onlyMine := spec
	onlyMine.SecretBindings = []machineapi.SecretBinding{{Placeholder: "{{only}}", Secret: only}}
	_, _, err = c.Other.CreateMachine(ctx, theirName, onlyMine)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeSecretNotFound, "a binding of another caller's secret")
	_, err = c.Other.Machine(ctx, theirName)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "the refused create made nothing")
	sharedName := spec
	sharedName.SecretBindings = []machineapi.SecretBinding{{Placeholder: "CONFORMANCE_TOKEN", Secret: name}}
	_, created, err = c.Other.CreateMachine(ctx, theirName, sharedName)
	require.NoError(t, err, "the other caller binds its own secret of the same name")
	assert.True(t, created)

	for what, change := range map[string]func(*machineapi.Spec){
		"an address for a gateway host": func(s *machineapi.Spec) { s.GatewayHosts = []string{"192.0.2.1"} },
		"a gateway host named twice":    func(s *machineapi.Spec) { s.GatewayHosts = []string{"a.conformance.example", "a.conformance.example"} },
		"an empty placeholder": func(s *machineapi.Spec) {
			s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "", Secret: name}}
		},
		"a placeholder with a space": func(s *machineapi.Spec) {
			s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "A B", Secret: name}}
		},
		"a placeholder twice": func(s *machineapi.Spec) {
			s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "TOKEN", Secret: name}, {Placeholder: "TOKEN", Secret: second}}
		},
		"a placeholder inside another": func(s *machineapi.Spec) {
			s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "TOKEN", Secret: name}, {Placeholder: "MY_TOKEN_2", Secret: second}}
		},
		"a secret name that is not a DNS label": func(s *machineapi.Spec) {
			s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "TOKEN", Secret: "Not_A_Label"}}
		},
	} {
		bad, n := spec, unique("gateway-bad")
		change(&bad)
		t.Cleanup(func() { _ = c.Caller.DeleteMachine(context.Background(), n) })
		_, _, err = c.Caller.CreateMachine(ctx, n, bad)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, what)
	}

	require.NoError(t, c.Caller.DeleteSecret(ctx, only), "a secret a Machine binds can be deleted")
	_, err = c.Caller.Secret(ctx, only)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "a deleted secret")
	refused(t, c.Caller.DeleteSecret(ctx, only), http.StatusNotFound, machineapi.CodeNotFound, "a deleted secret's delete")
	read, err = c.Caller.Machine(ctx, machine)
	require.NoError(t, err)
	assert.Equal(t, spec.SecretBindings, read.Spec.SecretBindings, "the Machine keeps its bindings")
	_, created, err = c.Caller.PutSecret(ctx, only, seal(caller, only, machineapi.SecretRequest{Hosts: hosts}, value, ""))
	require.NoError(t, err)
	assert.True(t, created, "the name is free again")

	// Release 6: the opt-ins and the providers are kept and read back, and what is secret is not.
	s, _, err = c.Caller.PutSecret(ctx, second, seal(caller, second, machineapi.SecretRequest{Hosts: hosts, Body: true, Query: true}, value, ""))
	require.NoError(t, err)
	assert.Equal(t, machineapi.Secret{Name: second, Hosts: hosts, KeyID: key.ID, Body: true, Query: true, Provider: machineapi.ProviderFixed}, s, "the opt-ins are kept")
	s, _, err = c.Caller.PutSecret(ctx, second, seal(caller, second, machineapi.SecretRequest{Hosts: hosts, Provider: machineapi.ProviderFixed}, value, ""))
	require.NoError(t, err)
	assert.Equal(t, answered(second, hosts), s, "a PUT replaces the opt-ins: absent they are off")
	pemKey := "-----BEGIN RSA PRIVATE KEY-----\n" + pem + "\n-----END RSA PRIVATE KEY-----\n"
	githubApp := &machineapi.GitHubApp{AppID: 42, InstallationID: 77, API: "https://ghe.conformance.example/api/v3"}
	github := seal(caller, app, machineapi.SecretRequest{Hosts: hosts, Provider: machineapi.ProviderGitHubApp, GitHubApp: githubApp}, pemKey, "")
	s, created, err = c.Caller.PutSecret(ctx, app, github)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, machineapi.Secret{Name: app, Hosts: hosts, KeyID: key.ID, Provider: machineapi.ProviderGitHubApp, GitHubApp: githubApp}, s)
	client := &machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "client", ClientAuth: machineapi.ClientAuthPost, Scope: "read write"}
	oauthReq := seal(caller, oauth, machineapi.SecretRequest{Hosts: hosts, Query: true, Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: client}, value, clientSecret)
	require.NotEmpty(t, oauthReq.OAuthRefresh.SealedClientSecret)
	s, _, err = c.Caller.PutSecret(ctx, oauth, oauthReq)
	require.NoError(t, err)
	wantOAuth := *client
	wantOAuth.SealedClientSecret = machineapi.Redacted
	assert.Equal(t, machineapi.Secret{Name: oauth, Hosts: hosts, KeyID: key.ID, Query: true, Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: &wantOAuth}, s, "the sealed client secret is answered <set>")
	got, err = c.Caller.Secret(ctx, oauth)
	require.NoError(t, err)
	assert.Equal(t, s, got, "a read answers what the PUT did")
	reused := oauthReq.Clone()
	reused.Sealed = seal(caller, oauth, machineapi.SecretRequest{Hosts: hosts[:1], Query: true, Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: client}, value, "").Sealed
	reused.Hosts = hosts[:1]
	_, _, err = c.Caller.PutSecret(ctx, oauth, reused)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "the held sealed client secret with fewer hosts")
	public := seal(caller, oauth, machineapi.SecretRequest{Hosts: hosts, Query: true, Provider: machineapi.ProviderOAuthRefresh,
		OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "client", ClientAuth: machineapi.ClientAuthNone}}, value, "")
	s, _, err = c.Caller.PutSecret(ctx, oauth, public)
	require.NoError(t, err, "a public client has no secret")
	assert.Equal(t, public.OAuthRefresh, s.OAuthRefresh)
	sealedSecret := oauthReq.OAuthRefresh.SealedClientSecret
	oauthWith := func(o machineapi.OAuthRefresh) machineapi.SecretRequest {
		r := oauthReq.Clone()
		r.OAuthRefresh = &o
		return r
	}
	for what, r := range map[string]machineapi.SecretRequest{
		"a provider that is unknown":         with(func(r *machineapi.SecretRequest) { r.Provider = "vault" }),
		"a fixed secret that names an App":   with(func(r *machineapi.SecretRequest) { r.GitHubApp = githubApp }),
		"a fixed secret that names a client": with(func(r *machineapi.SecretRequest) { r.OAuthRefresh = client }),
		"a githubApp that names no App":      with(func(r *machineapi.SecretRequest) { r.Provider = machineapi.ProviderGitHubApp }),
		"a githubApp that names a client": with(func(r *machineapi.SecretRequest) {
			r.Provider, r.GitHubApp, r.OAuthRefresh = machineapi.ProviderGitHubApp, githubApp, client
		}),
		"a githubApp with no App id": with(func(r *machineapi.SecretRequest) {
			r.Provider, r.GitHubApp = machineapi.ProviderGitHubApp, &machineapi.GitHubApp{InstallationID: 1}
		}),
		"a githubApp whose App id JSON cannot carry exactly": with(func(r *machineapi.SecretRequest) {
			r.Provider, r.GitHubApp = machineapi.ProviderGitHubApp, &machineapi.GitHubApp{AppID: sealed.MaxJSONInteger + 1, InstallationID: 1}
		}),
		"a githubApp whose installation id JSON cannot carry exactly": with(func(r *machineapi.SecretRequest) {
			r.Provider, r.GitHubApp = machineapi.ProviderGitHubApp, &machineapi.GitHubApp{AppID: 1, InstallationID: sealed.MaxJSONInteger + 1}
		}),
		"a githubApp whose api is http": with(func(r *machineapi.SecretRequest) {
			r.Provider, r.GitHubApp = machineapi.ProviderGitHubApp, &machineapi.GitHubApp{AppID: 1, InstallationID: 1, API: "http://api.conformance.example"}
		}),
		"an oauthRefresh that names no client": with(func(r *machineapi.SecretRequest) { r.Provider = machineapi.ProviderOAuthRefresh }),
		"an oauthRefresh whose endpoint is http": oauthWith(machineapi.OAuthRefresh{TokenURL: "http://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthPost, SealedClientSecret: sealedSecret}),
		"an oauthRefresh with no clientAuth": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c"}),
		"an oauthRefresh by secret with none": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthBasic}),
		"a public oauthRefresh with a sealed secret": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthNone, SealedClientSecret: sealedSecret}),
		"an oauthRefresh whose sealed secret is not base64": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthBasic, SealedClientSecret: "not base64!"}),
		"an oauthRefresh with a plaintext client secret": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthBasic, ClientSecret: clientSecret}),
		"an oauthRefresh with a plaintext and a sealed client secret": oauthWith(machineapi.OAuthRefresh{TokenURL: "https://idp.conformance.example/token", ClientID: "c",
			ClientAuth: machineapi.ClientAuthBasic, ClientSecret: clientSecret, SealedClientSecret: sealedSecret}),
	} {
		_, _, err = c.Caller.PutSecret(ctx, app, r)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, what)
		leaks([]byte(err.Error()), "the refusal of "+what)
	}
	got, err = c.Caller.Secret(ctx, app)
	require.NoError(t, err)
	assert.Equal(t, machineapi.Secret{Name: app, Hosts: hosts, KeyID: key.ID, Provider: machineapi.ProviderGitHubApp, GitHubApp: githubApp}, got, "no refused PUT changed the secret")

	for _, path := range []string{"secrets/" + name, "secrets/" + app, "secrets/" + oauth, "secrets", "machines/" + machine, "machines", "events", "gateway-keys"} {
		status, answer := c.send(t, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, status, "GET %s: %s", path, answer)
		leaks(answer, "GET "+path)
	}
}

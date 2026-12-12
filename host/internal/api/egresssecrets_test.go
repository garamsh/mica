package api

import (
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/hostapi/hostapitest"
	"github.com/garamsh/mvmd/lib/wire"
)

// clientSecretValue is the OAuth client's sealed secret of the tests' oauthRefresh secret, held as
// a sealed value is, and appValue and refreshValue the sealed values of the other two secrets.
var (
	clientSecretValue = sealedOf("sealed-cs-MARKER-51c0a7")
	appValue          = sealedOf("sealed-app-MARKER-RSA")
	refreshValue      = sealedOf("sealed-rt-MARKER-2b7f")
	llmValue          = sealedOf("sealed-llm-MARKER-9d1e")
)

// secretsSet is a set of four secrets of alice, one of each provider, every field set.
func secretsSet(rev int64) hostapi.GatewaySecrets {
	return hostapi.GatewaySecrets{Revision: rev, Secrets: []hostapi.GatewaySecret{
		{Caller: "alice", Name: "github", Hosts: []string{"api.github.com"}, Sealed: hostapi.SecretValue(secretValue), KeyID: testKeyID,
			Body: true, Query: true, Provider: "fixed"},
		{Caller: "alice", Name: "app", Hosts: []string{"api.github.com"}, Sealed: hostapi.SecretValue(appValue), KeyID: testKeyID,
			Provider: "githubApp", GitHubApp: &hostapi.GatewayGitHubApp{AppID: 7, InstallationID: 11, API: "https://ghe.example/api/v3"}},
		{Caller: "alice", Name: "oauth", Hosts: []string{"example.com"}, Sealed: hostapi.SecretValue(refreshValue), KeyID: testKeyID, Provider: "oauthRefresh",
			OAuthRefresh: &hostapi.GatewayOAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid", ClientAuth: "client_secret_post",
				SealedClientSecret: hostapi.SecretValue(clientSecretValue), Scope: "repo read"}},
		{Caller: "alice", Name: "claude", Hosts: []string{"api.anthropic.com"}, Sealed: hostapi.SecretValue(llmValue), KeyID: testKeyID, Provider: "llm",
			LLM: &hostapi.GatewayLLM{Provider: "anthropic", AllowedModels: []string{"m-a", "m-b"}, RequestsPerMinute: 30, TokensPerDay: 1000}},
	}}
}

// bindingAll is a create whose gateway binds every secret of secretsSet.
func bindingAll() map[string]any {
	b := createBody()
	g := boundGateway()
	g["bindings"] = []map[string]any{
		{"placeholder": "GITHUB_TOKEN_PLACEHOLDER", "caller": "alice", "secret": "github"},
		{"placeholder": "APP_TOKEN_PLACEHOLDER", "caller": "alice", "secret": "app"},
		{"placeholder": "OAUTH_TOKEN_PLACEHOLDER", "caller": "alice", "secret": "oauth"},
		{"placeholder": "LLM_TOKEN_PLACEHOLDER", "caller": "alice", "secret": "claude"},
	}
	b["gateway"] = g
	return b
}

// putSecrets puts body to PUT /v1/egress/secrets as c, raw when it is a string.
func (e *env) putSecrets(t *testing.T, c *http.Client, body any, token string) (int, []byte) {
	t.Helper()
	raw, ok := body.(string)
	if !ok && token == "" {
		return e.do(t, c, "PUT", "/v1/egress/secrets", body)
	}
	require.True(t, ok, "a body with a token is raw")
	req, err := http.NewRequest("PUT", "https://"+e.addr+"/v1/egress/secrets", strings.NewReader(raw))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set(wire.LeaderTokenHeader, token)
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// tableSecrets are the secrets of the gateway's table by name, which it holds while a workspace
// binds them.
func tableSecrets(t *testing.T, e *env) map[string]egressapi.Secret {
	t.Helper()
	tb, ok := e.egress.Table()
	require.True(t, ok, "the gateway holds a table")
	out := map[string]egressapi.Secret{}
	for _, s := range tb.Secrets {
		out[s.Name] = s
	}
	return out
}

func TestEgressSecrets_TheGatewayTakesEverySecretWithEveryField(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(1), "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	assert.Empty(t, b, "the answer repeats nothing")
	code, b = e.do(t, c, "POST", "/v1/microvms", bindingAll())
	require.Equal(t, http.StatusCreated, code, "a create that binds them is taken once the host holds them: %s", b)

	assert.Equal(t, map[string]egressapi.Secret{
		"github": {SecretRef: egressapi.SecretRef{Caller: "alice", Name: "github"}, Hosts: []string{"api.github.com"}, Sealed: secretValue,
			KeyID: testKeyID, Body: true, Query: true, Provider: "fixed"},
		"app": {SecretRef: egressapi.SecretRef{Caller: "alice", Name: "app"}, Hosts: []string{"api.github.com"},
			Sealed: appValue, KeyID: testKeyID, Provider: "githubApp",
			GitHubApp: &egressapi.GitHubApp{AppID: 7, InstallationID: 11, API: "https://ghe.example/api/v3"}},
		"oauth": {SecretRef: egressapi.SecretRef{Caller: "alice", Name: "oauth"}, Hosts: []string{"example.com"}, Sealed: refreshValue,
			KeyID: testKeyID, Provider: "oauthRefresh", OAuth: &egressapi.OAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid",
				ClientAuth: "client_secret_post", SealedClientSecret: clientSecretValue, Scope: "repo read"}},
		"claude": {SecretRef: egressapi.SecretRef{Caller: "alice", Name: "claude"}, Hosts: []string{"api.anthropic.com"}, Sealed: llmValue,
			KeyID: testKeyID, Provider: "llm", LLM: &egressapi.LLM{Provider: "anthropic", AllowedModels: []string{"m-a", "m-b"},
				Limits: egressapi.LLMLimits{RequestsPerMinute: 30, TokensPerDay: 1000}}},
	}, tableSecrets(t, e))
}

func TestEgressSecrets_ASetReplacesTheOneBeforeWhole(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(1), "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms", bindingAll())
	require.Equal(t, http.StatusCreated, code, string(b))

	code, b = e.putSecrets(t, c, hostapi.GatewaySecrets{Revision: 2, Secrets: []hostapi.GatewaySecret{}}, "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	for name, s := range tableSecrets(t, e) {
		assert.Empty(t, s.Sealed, "%s: the gateway no longer holds the sealed value of a secret the set left out", name)
		assert.Nil(t, s.OAuth, "%s: nor its client", name)
	}
}

func TestEgressSecrets_ALowerRevisionIsRefusedAndTheSameOneTaken(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(5), "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms", bindingAll())
	require.Equal(t, http.StatusCreated, code, string(b))

	code, b = e.putSecrets(t, c, hostapi.GatewaySecrets{Revision: 4, Secrets: []hostapi.GatewaySecret{}}, "")
	require.Equal(t, http.StatusConflict, code, string(b))
	assert.Equal(t, hostapi.CodeStaleSecrets, errorBody(t, b).Code)
	assert.Equal(t, secretValue, tableSecrets(t, e)["github"].Sealed, "the refused set changed nothing")

	code, b = e.putSecrets(t, c, hostapi.GatewaySecrets{Revision: 5, Secrets: []hostapi.GatewaySecret{}}, "")
	require.Equal(t, http.StatusNoContent, code, "control: the revision taken is taken again: %s", b)
	assert.Empty(t, tableSecrets(t, e)["github"].Sealed)
}

func TestEgressSecrets_AHostWithNoGatewayAnswers501(t *testing.T) {
	e := startWith(t, netip.Addr{})
	code, b := e.putSecrets(t, e.as(t, ProvisionerOrganization), secretsSet(1), "")
	require.Equal(t, http.StatusNotImplemented, code, string(b))
	assert.Contains(t, errorBody(t, b).Error, "--machine-gateway")
}

func TestEgressSecrets_ASingleHostRefusesASetFromOutside(t *testing.T) {
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.SingleHost = true })
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(1), "")
	require.Equal(t, http.StatusConflict, code, string(b))
	assert.Contains(t, errorBody(t, b).Error, "single-host")
	assert.Equal(t, 0, e.egress.Tables(), "the gateway was given nothing")
}

func TestEgressSecrets_AReaderIsRefused(t *testing.T) {
	e := start(t)
	code, b := e.putSecrets(t, e.as(t, ReaderOrganization), secretsSet(1), "")
	require.Equal(t, http.StatusForbidden, code, string(b))
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, http.StatusConflict, code, "the host was given no secret: %s", b)
}

func TestEgressSecrets_AnEarlierLeadersSetIsRefused(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	empty := `{"revision":1,"secrets":[]}`
	code, b := e.putSecrets(t, c, empty, "20")
	require.Equal(t, http.StatusNoContent, code, string(b))
	code, b = e.putSecrets(t, c, `{"revision":2,"secrets":[{"caller":"alice","name":"github","hosts":["api.github.com"],"sealed":"`+secretValue+`","keyId":"`+testKeyID+`"}]}`, "19")
	require.Equal(t, http.StatusConflict, code, string(b))
	assert.Equal(t, hostapi.CodeStaleLeader, errorBody(t, b).Code)
	code, b = e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, http.StatusConflict, code, "the earlier leader's set did not reach the gateway: %s", b)
}

func TestEgressSecrets_ABodyThatIsNotTheCallsJSONIsRefusedWithoutItsWords(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	for _, body := range []string{
		`{"` + secretValue + `":1}`,
		`{"revision":1,"secrets":[{"caller":"alice","name":"github","hosts":["api.github.com"],"sealed":"` + secretValue + `","extra":1}]}`,
		`{"revision":1,"secrets":[{"caller":"alice","name":"github","sealed":"` + secretValue + `"}]} {}`,
		`{"revision":"` + secretValue + `"}`,
		`{"revision":1,"secrets":[{"sealed":"` + secretValue,
		`{"revision":1,"secrets":[{"caller":"alice","name":"github","hosts":["api.github.com"],"value":"` + secretValue + `"}]}`,
	} {
		code, b := e.putSecrets(t, c, body, "")
		require.Equal(t, http.StatusBadRequest, code, "%s: %s", body, b)
		assert.Equal(t, "the body is not one JSON object of the fields the API names", errorBody(t, b).Error)
	}
	assert.Equal(t, 0, e.egress.Tables(), "the gateway was given nothing")
	assert.NotContains(t, e.egressLog.String(), secretValue)
}

func TestEgressSecrets_ASecretTheGatewayWouldNotPutInIsInvalid(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	for name, change := range map[string]func(*hostapi.GatewaySecret){
		"provider":                   func(s *hostapi.GatewaySecret) { s.Provider = "unknown" },
		"caller":                     func(s *hostapi.GatewaySecret) { s.Caller = "Alice" },
		"no host":                    func(s *hostapi.GatewaySecret) { s.Hosts = nil },
		"no sealed value":            func(s *hostapi.GatewaySecret) { s.Sealed = "" },
		"a sealed value not base64":  func(s *hostapi.GatewaySecret) { s.Sealed += "\n" },
		"a sealed value too short":   func(s *hostapi.GatewaySecret) { s.Sealed = "AAAA" },
		"no key ID":                  func(s *hostapi.GatewaySecret) { s.KeyID = "" },
		"a key ID not lowercase hex": func(s *hostapi.GatewaySecret) { s.KeyID = strings.ToUpper(testKeyID) },
		"no secret":                  func(s *hostapi.GatewaySecret) { s.OAuthRefresh.SealedClientSecret = "" },
	} {
		set := secretsSet(1)
		i := 0
		if name == "no secret" {
			i = 2
		}
		change(&set.Secrets[i])
		code, b := e.putSecrets(t, c, set, "")
		require.Equal(t, http.StatusUnprocessableEntity, code, "%s: %s", name, b)
		assert.NotContains(t, string(b), secretValue, name)
		assert.NotContains(t, string(b), clientSecretValue, name)
	}
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, http.StatusConflict, code, "no refused set reached the gateway: %s", b)
	code, b = e.putSecrets(t, c, secretsSet(1), "")
	assert.Equal(t, http.StatusNoContent, code, "control: the set unchanged is taken: %s", b)
}

func TestEgressSecrets_AGatewayThatDoesNotTakeTheSetIs503(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(1), "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms", bindingAll())
	require.Equal(t, http.StatusCreated, code, string(b))
	e.egress.Down(true)
	code, b = e.putSecrets(t, c, hostapi.GatewaySecrets{Revision: 2, Secrets: []hostapi.GatewaySecret{}}, "")
	require.Equal(t, http.StatusServiceUnavailable, code, string(b))
	e.egress.Down(false)
	code, b = e.putSecrets(t, c, hostapi.GatewaySecrets{Revision: 1, Secrets: []hostapi.GatewaySecret{}}, "")
	assert.Equal(t, http.StatusNoContent, code, "a set the gateway did not take is not taken: a lower revision still is: %s", b)
}

func TestEgressSecrets_NoAnswerAndNoLogLineHoldsAValue(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.putSecrets(t, c, secretsSet(3), "")
	require.Equal(t, http.StatusNoContent, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms", bindingAll())
	require.Equal(t, http.StatusCreated, code, string(b))
	var answers strings.Builder
	answers.WriteString(string(b))
	for _, set := range []hostapi.GatewaySecrets{secretsSet(2), secretsSet(3)} {
		e.egress.Down(set.Revision == 3)
		_, b = e.putSecrets(t, c, set, "")
		answers.WriteString(string(b))
	}
	assert.NotEmpty(t, e.egressLog.String(), "control: the calls were logged")
	for _, v := range []string{secretValue, clientSecretValue, refreshValue, appValue} {
		assert.NotContains(t, answers.String(), v)
		assert.NotContains(t, e.egressLog.String(), v)
	}
}

func TestEgressSecrets_ConformsToTheHostAPI(t *testing.T) {
	e := start(t)
	c := hostapi.NewClient("https://"+e.addr, e.as(t, ProvisionerOrganization))
	hostapitest.GatewaySecrets(t, c, secretsSet(0), 10)
}

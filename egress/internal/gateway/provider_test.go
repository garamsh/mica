package gateway_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// tokenEndpoint is a fake GitHub API over TLS, at tokens.example.com, that answers an access token
// request with the next token, each beginning with marker, or with status when it is set. Its
// certificate chains to a root the gateway trusts unless untrusted is set.
type tokenEndpoint struct {
	untrusted bool
	// oauth makes it an OAuth token endpoint at /token: it answers a refresh grant with the next
	// access token and rotates the refresh token, or with status and body when status is set.
	oauth bool
	body  string
	forms []url.Values

	mu     sync.Mutex
	asked  int
	jwts   []string
	status int
}

func (e *tokenEndpoint) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asked
}

// serveTokens starts e at tokens.example.com, resolving to addr, with a certificate a root the
// gateway trusts signs, and returns the App secret's key in PEM.
func (f *fixture) serveTokens(e *tokenEndpoint, addr netip.Addr) string {
	is := newIssuer(f.t)
	if !e.untrusted {
		f.roots.AddCert(is.cert)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(f.t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: "tokens.example.com"},
		DNSNames: []string{"tokens.example.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, is.cert, &key.PublicKey, is.key)
	require.NoError(f.t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.asked++
		if e.oauth {
			_ = r.ParseForm()
			e.forms = append(e.forms, r.PostForm)
			if e.status != 0 {
				w.WriteHeader(e.status)
				_, _ = w.Write([]byte(e.body))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("%saccess%d", marker, e.asked),
				"refresh_token": fmt.Sprintf("%srotated%d", marker, e.asked), "expires_in": 3600})
			return
		}
		e.jwts = append(e.jwts, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if r.URL.Path != "/app/installations/77/access_tokens" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if e.status != 0 {
			w.WriteHeader(e.status)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("%stoken%d", marker, e.asked), "expires_at": time.Now().Add(time.Hour)})
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	f.t.Cleanup(srv.Close)
	f.mu.Lock()
	f.names["tokens.example.com"] = []netip.Addr{addr}
	f.targets[addr] = srv.Listener.Addr().String()
	f.mu.Unlock()

	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(f.t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

// appFixture is secretFixture whose github secret is a GitHub App's, its tokens from e at addr.
func appFixture(t *testing.T, e *tokenEndpoint, addr netip.Addr) (*fixture, func() int32, string) {
	f, hits := secretFixture(t, []string{"api.github.com"}, secret{})
	key := f.serveTokens(e, addr)
	tbl := secretTable([]string{"api.github.com"}, secret{Value: key, Provider: egressapi.ProviderGitHubApp,
		GitHubApp: &egressapi.GitHubApp{AppID: 42, InstallationID: 77, API: "https://tokens.example.com"}})
	require.NoError(t, f.gw.SetTable(tbl))
	t.Cleanup(func() {
		body := strings.Split(strings.TrimSpace(key), "\n")[1]
		assert.NotContains(t, f.log.String(), body, "a log line holds the App's key")
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, jwt := range e.jwts {
			assert.NotContains(t, f.log.String(), jwt, "a log line holds the App's JWT")
		}
	})
	return f, hits.Load, key
}

func TestGateway_PutsInAGitHubAppsInstallationTokenAndReusesIt(t *testing.T) {
	e := &tokenEndpoint{}
	f, hits, key := appFixture(t, e, publicAddr2)
	cl := f.client()

	for i := range 2 {
		status, got, answer := do(t, cl, newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
		require.Equal(t, http.StatusOK, status, answer)
		assert.Equal(t, "Bearer "+marker+"token1", got.Header.Get("Authorization"), "request %d: the token is put in, and reused", i)
		assert.NotContains(t, got.Header.Get("Authorization"), key)
	}
	assert.EqualValues(t, 2, hits())
	assert.Equal(t, 1, e.count(), "one token for the secret while it is far from its expiry")
	assert.Equal(t, []any{"alice/github"}, f.waitLine("egress request")["secrets"])
}

func TestGateway_RefusesARequestWhenTheTokenCannotBeObtained(t *testing.T) {
	tests := []struct {
		name      string
		addr      netip.Addr
		status    int
		untrusted bool
		reason    string
	}{
		{"the provider refuses", publicAddr2, http.StatusUnauthorized, false,
			"the gateway could not obtain a token for alice/github: the provider answered 401"},
		{"the provider's name resolves into a forbidden prefix", machineAddr, 0, false,
			"the gateway could not obtain a token for alice/github: the provider could not be reached: the destination resolves only to addresses a workspace may not reach"},
		{"the provider's certificate does not verify", publicAddr2, 0, true,
			"the gateway could not obtain a token for alice/github: the provider could not be reached: its certificate did not verify"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &tokenEndpoint{status: tt.status, untrusted: tt.untrusted}
			f, hits, _ := appFixture(t, e, tt.addr)
			cl := f.client()

			status, _, _ := do(t, cl, newRequest(t, http.MethodGet, "https://api.github.com/x", ""))
			require.Equal(t, http.StatusOK, status, "control: a request that needs no token is forwarded")

			status, _, answer := do(t, cl, newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
			assert.Equal(t, http.StatusBadGateway, status)
			assert.Contains(t, answer, tt.reason)
			assert.EqualValues(t, 1, hits(), "the request is not forwarded, with the placeholder or the key")
			var refused map[string]any
			for _, l := range f.log.lines(t) {
				if l["msg"] == "egress refused" {
					refused = l
				}
			}
			require.NotNil(t, refused)
			assert.Equal(t, tt.reason, refused["reason"])
		})
	}
}

// oauthFixture is secretFixture whose github secret is an OAuth refresh token's, its access tokens
// from e at addr, with the refresh token and the client secret as markers no log line may hold.
func oauthFixture(t *testing.T, e *tokenEndpoint, addr netip.Addr) (*fixture, func() int32) {
	e.oauth = true
	f, hits := secretFixture(t, []string{"api.github.com"}, secret{})
	f.serveTokens(e, addr)
	tbl := secretTable([]string{"api.github.com"}, secret{Value: marker + "refresh", Provider: egressapi.ProviderOAuthRefresh,
		OAuth: &egressapi.OAuthRefresh{TokenURL: "https://tokens.example.com/token", ClientID: "client",
			ClientAuth: egressapi.ClientAuthPost, ClientSecret: marker + "clientsecret"}})
	require.NoError(t, f.gw.SetTable(tbl))
	t.Cleanup(func() {
		for _, m := range []string{marker + "refresh", marker + "clientsecret", marker + "access", marker + "rotated", "DESCRIPTION"} {
			assert.NotContains(t, f.log.String(), m, "a log line holds a refresh token, a client secret, an access token or an error description")
		}
	})
	return f, hits.Load
}

func TestGateway_PutsInAnAccessTokenAnOAuthRefreshTokenObtainsAndRotatesTheRefreshToken(t *testing.T) {
	e := &tokenEndpoint{}
	f, hits := oauthFixture(t, e, publicAddr2)
	cl := f.client()

	for range 2 {
		status, got, answer := do(t, cl, newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
		require.Equal(t, http.StatusOK, status, answer)
		assert.Equal(t, "Bearer "+marker+"access1", got.Header.Get("Authorization"))
	}
	assert.EqualValues(t, 2, hits())
	assert.Equal(t, 1, e.count(), "the access token is reused")
	assert.Equal(t, marker+"refresh", e.forms[0].Get("refresh_token"))

	// The same table given again keeps the rotated token; the access token is not asked for again.
	require.NoError(t, f.gw.SetTable(secretTable([]string{"api.github.com"}, secret{Value: marker + "refresh", Provider: egressapi.ProviderOAuthRefresh,
		OAuth: &egressapi.OAuthRefresh{TokenURL: "https://tokens.example.com/token", ClientID: "client",
			ClientAuth: egressapi.ClientAuthPost, ClientSecret: marker + "clientsecret"}})))
	status, got, _ := do(t, cl, newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+marker+"access1", got.Header.Get("Authorization"))
	assert.Equal(t, 1, e.count())
}

func TestGateway_RefusesARequestWhenTheOAuthEndpointFails(t *testing.T) {
	tests := []struct {
		name      string
		addr      netip.Addr
		status    int
		body      string
		untrusted bool
		reason    string
	}{
		{"invalid_grant", publicAddr2, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"DESCRIPTION"}`, false,
			"the gateway could not obtain a token for alice/github: the provider answered 400 (invalid_grant)"},
		{"a server error", publicAddr2, http.StatusInternalServerError, `DESCRIPTION`, false,
			"the gateway could not obtain a token for alice/github: the provider answered 500"},
		{"a certificate the trust store refuses", publicAddr2, 0, "", true,
			"the gateway could not obtain a token for alice/github: the provider could not be reached: its certificate did not verify"},
		{"an endpoint that resolves to loopback", netip.MustParseAddr("127.0.0.1"), 0, "", false,
			"the gateway could not obtain a token for alice/github: the provider could not be reached: the destination resolves only to addresses a workspace may not reach"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &tokenEndpoint{status: tt.status, body: tt.body, untrusted: tt.untrusted}
			f, hits := oauthFixture(t, e, tt.addr)

			status, _, answer := do(t, f.client(), newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN"))
			assert.Equal(t, http.StatusBadGateway, status)
			assert.Contains(t, answer, tt.reason)
			assert.EqualValues(t, 0, hits(), "the request is not forwarded, with the placeholder or the refresh token")
		})
	}
}

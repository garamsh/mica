package nodeauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi/dpop"
)

func bearer(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/namespaces/a/sandboxes/b/wake", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

// without answers the caller as a test compares it, once its credential expires at until.
func without(t *testing.T, until time.Time, c node.Caller) node.Caller {
	t.Helper()
	assert.WithinDuration(t, until, c.Expires, 2*time.Second)
	c.Expires = time.Time{}
	return c
}

func withCerts(r *http.Request, certs ...*x509.Certificate) *http.Request {
	r.TLS = &tls.ConnectionState{PeerCertificates: certs}
	return r
}

func refusal(t *testing.T, err error) *node.AuthenticationError {
	t.Helper()
	var authErr *node.AuthenticationError
	require.True(t, errors.As(err, &authErr), "want an AuthenticationError, got %v", err)
	return authErr
}

// servedAs is a node agent that is served as these hosts.
func servedAs(hosts ...string) func(string) bool {
	return func(host string) bool { return slices.Contains(hosts, host) }
}

// oidcSetup is an authenticator over one fake OIDC issuer.
func oidcSetup(t *testing.T, groupsPrefix string) (*Authenticator, *fakeIssuer, signer) {
	t.Helper()
	key := newSigner(t, "k1")
	issuer := newFakeIssuer(t, key.public())
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Enabled: new(false)},
		JWT: []JWTIssuer{{
			Issuer: Issuer{URL: issuer.srv.URL, Audiences: []string{"node"}, CertificateAuthority: issuer.caFile},
			ClaimMappings: ClaimMappings{
				Username: PrefixedClaim{Claim: "sub", Prefix: new("idp:")},
				Groups:   &PrefixedClaim{Claim: "groups", Prefix: new(groupsPrefix)},
				Extra:    []ExtraClaim{{Key: "example.com/team", Claim: "team"}},
			},
			MaxTokenLifetime: time.Hour,
		}},
	}, nil, dpop.NewFirstVerifier(), servedAs("example.com", "node"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	return a, issuer, key
}

func TestAuthenticate_OIDCTokenMapsItsClaims(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	token := key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", 10*time.Minute), map[string]any{"groups": []string{"ops", "dev"}, "team": "infra"})
	caller, err := a.Authenticate(bearer(token))
	require.NoError(t, err)
	assert.Equal(t, node.Caller{
		Name:       "idp:alice",
		Source:     "oidc",
		Issuer:     issuer.srv.URL,
		Groups:     []string{"idp:ops", "idp:dev"},
		Attributes: map[string][]string{"example.com/team": {"infra"}},
	}, without(t, time.Now().Add(10*time.Minute+jwtLeeway), caller))
}

func TestAuthenticate_ActorIsTheOutermostAct(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	claims := stdClaims(issuer.srv.URL, "alice", "node", 10*time.Minute)
	withAct := func(act any) string { return key.sign(t, claims, map[string]any{"act": act}) }

	caller, err := a.Authenticate(bearer(withAct(map[string]any{"iss": "https://bots.example", "sub": "bot-b"})))
	require.NoError(t, err)
	assert.Equal(t, "idp:alice", caller.Name)
	assert.Equal(t, node.Actor{Issuer: "https://bots.example", Subject: "bot-b"}, caller.Actor)

	nested := map[string]any{"iss": "https://bots.example", "sub": "bot-b", "act": map[string]any{"iss": "https://bots.example", "sub": "bot-a"}}
	caller, err = a.Authenticate(bearer(withAct(nested)))
	require.NoError(t, err)
	assert.Equal(t, node.Actor{Issuer: "https://bots.example", Subject: "bot-b"}, caller.Actor)

	caller, err = a.Authenticate(bearer(withAct(map[string]any{"sub": "bot-c"})))
	require.NoError(t, err)
	assert.Equal(t, node.Actor{Subject: "bot-c"}, caller.Actor, "iss is optional in RFC 8693")

	// A nested act that is no object decides nothing either.
	caller, err = a.Authenticate(bearer(withAct(map[string]any{"iss": "i", "sub": "s", "act": "x"})))
	require.NoError(t, err)
	assert.Equal(t, node.Actor{Issuer: "i", Subject: "s"}, caller.Actor)
}

func TestAuthenticate_TokenWithoutActHasNoActor(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	caller, err := a.Authenticate(bearer(key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", 10*time.Minute), nil)))
	require.NoError(t, err)
	assert.True(t, caller.Actor.IsZero())
}

func TestAuthenticate_MalformedActRefusesTheToken(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	claims := stdClaims(issuer.srv.URL, "alice", "node", 10*time.Minute)
	for name, act := range map[string]any{
		"a string":              "bot-1",
		"a list":                []any{"bot-1"},
		"null":                  nil,
		"empty":                 map[string]any{},
		"a sub over the limit":  map[string]any{"iss": "i", "sub": strings.Repeat("s", maxActorLength+1)},
		"an iss over the limit": map[string]any{"iss": strings.Repeat("i", maxActorLength+1), "sub": "bot-1"},
		"an empty iss":          map[string]any{"iss": "", "sub": "bot-1"},
		"no sub":                map[string]any{"iss": "https://bots.example"},
		"an empty sub":          map[string]any{"iss": "https://bots.example", "sub": ""},
		"a number sub":          map[string]any{"iss": "https://bots.example", "sub": 7},
		"a list iss":            map[string]any{"iss": []any{"a"}, "sub": "bot-1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.Authenticate(bearer(key.sign(t, claims, map[string]any{"act": act})))
			assert.True(t, refusal(t, err).TokenGiven)
		})
	}
}

// boundSetup is an authenticator, a token bound to a key, and what signs a proof for a wake with it.
func boundSetup(t *testing.T) (a *Authenticator, token string, prove func(change func(*dpop.Request)) string) {
	t.Helper()
	a, issuer, signs := oidcSetup(t, "idp:")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	thumbprint, err := dpop.Thumbprint(&key.PublicKey)
	require.NoError(t, err)
	token = signs.sign(t, stdClaims(issuer.srv.URL, "alice", "node", 10*time.Minute), map[string]any{"cnf": map[string]any{"jkt": thumbprint}})
	return a, token, func(change func(*dpop.Request)) string {
		t.Helper()
		r := dpop.Request{Method: http.MethodPost, URL: "http://example.com/v1/namespaces/a/sandboxes/b/wake", Token: token}
		change(&r)
		proof, err := dpop.Sign(key, r)
		require.NoError(t, err)
		return proof
	}
}

func TestAuthenticate_ABoundTokenNeedsAProofForTheRequest(t *testing.T) {
	a, token, prove := boundSetup(t)
	with := func(proofs ...string) *http.Request {
		r := bearer(token)
		r.Header.Set("Authorization", "DPoP "+token)
		r.Header["Dpop"] = proofs
		return r
	}
	asBearer := bearer(token)
	asBearer.Header.Set("DPoP", prove(func(*dpop.Request) {}))
	same := func(*dpop.Request) {}
	good := prove(same)
	caller, err := a.Authenticate(with(good))
	require.NoError(t, err)
	assert.Equal(t, "idp:alice", caller.Name)

	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	others, err := dpop.Sign(stranger, dpop.Request{Method: http.MethodPost, URL: "http://example.com/v1/namespaces/a/sandboxes/b/wake", Token: token})
	require.NoError(t, err)
	for name, r := range map[string]*http.Request{
		"no proof":            with(),
		"as a bearer token":   asBearer,
		"a used proof":        with(good),
		"two proofs":          with(prove(same), prove(same)),
		"another key's":       with(others),
		"for another method":  with(prove(func(r *dpop.Request) { r.Method = http.MethodGet })),
		"for another Sandbox": with(prove(func(r *dpop.Request) { r.URL = "http://example.com/v1/namespaces/a/sandboxes/c/wake" })),
		"for another token":   with(prove(func(r *dpop.Request) { r.Token = "another" })),
		"to a challenge":      with(prove(func(r *dpop.Request) { r.Nonce = "n" })),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.Authenticate(r)
			assert.True(t, refusal(t, err).TokenGiven)
		})
	}
	elsewhere := with(prove(func(r *dpop.Request) { r.URL = "http://other.example/v1/namespaces/a/sandboxes/b/wake" }))
	elsewhere.Host = "other.example"
	_, err = a.Authenticate(elsewhere)
	require.ErrorContains(t, refusal(t, err), "not served as", "a call and its proof that name another host")
	_, err = a.Authenticate(with(prove(same)))
	assert.NoError(t, err, "the control: a new proof")
}

func TestAuthenticate_ATokenBoundToNothingIsABearerToken(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	r := bearer("")
	r.Header.Set("Authorization", "DPoP "+key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", time.Minute), nil))
	_, err := a.Authenticate(r)
	assert.True(t, refusal(t, err).TokenGiven)
}

func TestVerifyToken_ProvesTheChallengeOfARenewal(t *testing.T) {
	a, token, prove := boundSetup(t)
	r := dpop.Request{Method: http.MethodGet, URL: "https://node/control", Token: token, Nonce: "n2"}
	_, err := a.VerifyToken(t.Context(), prove(func(p *dpop.Request) { *p = r; p.Nonce = "n1" }), r)
	require.Error(t, err)
	caller, err := a.VerifyToken(t.Context(), prove(func(p *dpop.Request) { *p = r }), r)
	require.NoError(t, err)
	assert.Equal(t, "idp:alice", caller.Name)
}

func TestAuthenticate_RefusesATokenBoundInAnotherWay(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	for name, cnf := range map[string]any{
		"to a certificate":  map[string]any{"x5t#S256": "abc"},
		"to a key and more": map[string]any{"jkt": "abc", "kid": "k"},
		"to nothing":        map[string]any{},
		"to an empty key":   map[string]any{"jkt": ""},
		"to a number":       map[string]any{"jkt": 7},
		"null":              nil,
		"a string":          "abc",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.Authenticate(bearer(key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", time.Minute), map[string]any{"cnf": cnf})))
			assert.ErrorContains(t, refusal(t, err), "cnf")
		})
	}
}

func TestAuthenticate_OIDCTokenRefusals(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	other := newSigner(t, "k1")
	iss := issuer.srv.URL
	hmac, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte("0123456789abcdef0123456789abcdef")}, nil)
	require.NoError(t, err)
	hmacToken, err := jwt.Signed(hmac).Claims(stdClaims(iss, "alice", "node", time.Minute)).Serialize()
	require.NoError(t, err)
	expired := stdClaims(iss, "alice", "node", time.Minute)
	expired.IssuedAt = jwt.NewNumericDate(time.Now().Add(-10 * time.Minute))
	expired.NotBefore = expired.IssuedAt
	expired.Expiry = jwt.NewNumericDate(time.Now().Add(-2 * time.Minute))
	for _, tc := range []struct{ name, token string }{
		{"another audience", key.sign(t, stdClaims(iss, "alice", "elsewhere", time.Minute), nil)},
		{"expired past the leeway", key.sign(t, expired, nil)},
		{"longer than the issuer's lifetime", key.sign(t, stdClaims(iss, "alice", "node", 2*time.Hour), nil)},
		{"another key under the same kid", other.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)},
		{"an issuer not configured", key.sign(t, stdClaims("https://evil.example.com", "alice", "node", time.Minute), nil)},
		{"HMAC", hmacToken},
		{"not a JWT", "abc.def"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.Authenticate(bearer(tc.token))
			assert.True(t, refusal(t, err).TokenGiven)
		})
	}
	// The control: the same key, claims and issuer verify.
	_, err = a.Authenticate(bearer(key.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)))
	assert.NoError(t, err)
}

func TestAuthenticate_RefusesAMappingIntoSystemNames(t *testing.T) {
	a, issuer, key := oidcSetup(t, "")
	token := key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", time.Minute), map[string]any{"groups": "system:masters"})
	_, err := a.Authenticate(bearer(token))
	refusal(t, err)

	control := key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", time.Minute), map[string]any{"groups": "masters"})
	caller, err := a.Authenticate(bearer(control))
	require.NoError(t, err)
	assert.Equal(t, []string{"masters"}, caller.Groups)
}

func TestKeySet_RefetchesOnAnUnknownKidAtMostEveryFiveMinutes(t *testing.T) {
	a, issuer, old := oidcSetup(t, "idp:")
	iss := issuer.srv.URL
	_, err := a.Authenticate(bearer(old.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)))
	require.NoError(t, err)
	require.Equal(t, int32(1), issuer.jwksCalls.Load())

	keys := a.issuers[0].(*oidcIssuer).keys
	clock := time.Now()
	keys.now = func() time.Time { return clock }
	rotated := newSigner(t, "k2")
	issuer.setKeys(old.public(), rotated.public())

	clock = clock.Add(time.Minute)
	_, err = a.Authenticate(bearer(rotated.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)))
	refusal(t, err)
	assert.Equal(t, int32(1), issuer.jwksCalls.Load(), "within 5 minutes of the last fetch an unknown kid fetches nothing")

	clock = clock.Add(5 * time.Minute)
	_, err = a.Authenticate(bearer(rotated.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)))
	require.NoError(t, err)
	assert.Equal(t, int32(2), issuer.jwksCalls.Load())

	clock = clock.Add(time.Hour)
	_, err = a.Authenticate(bearer(old.sign(t, stdClaims(iss, "alice", "node", time.Minute), nil)))
	require.NoError(t, err)
	assert.Equal(t, int32(3), issuer.jwksCalls.Load(), "keys an hour old are fetched again")
}

func TestAuthenticate_ServiceAccountTokenMapsAsTheAPIServerDoes(t *testing.T) {
	key := newSigner(t, "sa")
	const clusterIssuer = "https://kubernetes.default.svc.cluster.local"
	_, api := newFakeAPIServer(t, clusterIssuer, key.public())
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Audiences: []string{"sandbox-node-api"}, MaxTokenLifetime: time.Hour},
	}, api, dpop.NewFirstVerifier(), servedAs("example.com", "node"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	claims := stdClaims(clusterIssuer, "system:serviceaccount:team-a:manager", "sandbox-node-api", 10*time.Minute)
	claims.ID = "jti-1"
	token := key.sign(t, claims, map[string]any{"kubernetes.io": map[string]any{
		"namespace":      "team-a",
		"serviceaccount": map[string]string{"name": "manager", "uid": "sa-uid"},
		"pod":            map[string]string{"name": "manager-0", "uid": "pod-uid"},
		"node":           map[string]string{"name": "node-1", "uid": "node-uid"},
	}})
	caller, err := a.Authenticate(bearer(token))
	require.NoError(t, err)
	assert.True(t, caller.Actor.IsZero(), "a ServiceAccount token has no act")
	assert.Equal(t, node.Caller{
		Name:   "system:serviceaccount:team-a:manager",
		Source: "oidc",
		Issuer: clusterIssuer,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:team-a"},
		Attributes: map[string][]string{
			"authentication.kubernetes.io/pod-name":      {"manager-0"},
			"authentication.kubernetes.io/pod-uid":       {"pod-uid"},
			"authentication.kubernetes.io/node-name":     {"node-1"},
			"authentication.kubernetes.io/node-uid":      {"node-uid"},
			"authentication.kubernetes.io/credential-id": {"JTI=jti-1"},
		},
	}, without(t, time.Now().Add(10*time.Minute+jwtLeeway), caller))

	wrongAudience := key.sign(t, stdClaims(clusterIssuer, "system:serviceaccount:team-a:manager", "kubernetes", 10*time.Minute), map[string]any{"kubernetes.io": map[string]any{
		"namespace": "team-a", "serviceaccount": map[string]string{"name": "manager"},
	}})
	_, err = a.Authenticate(bearer(wrongAudience))
	refusal(t, err)
}

func TestAuthenticate_ServiceAccountIssuerNotReadSaysWhy(t *testing.T) {
	key := newSigner(t, "sa")
	const clusterIssuer = "https://kubernetes.default.svc.cluster.local"
	f, _ := newFakeAPIServer(t, clusterIssuer, key.public())
	// An identity the API server refuses discovery to, as the kubelet's is.
	dir := t.TempDir()
	stranger := key.sign(t, stdClaims(clusterIssuer, "system:node:bot-1", "https://kubernetes.default.svc", time.Hour), nil)
	api, err := NewAPIServer(f.srv.URL, writeFile(t, dir, "ca.crt", certPEM(f.srv.Certificate())), writeFile(t, dir, "token", []byte(stranger)), "mica")
	require.NoError(t, err)
	var logged bytes.Buffer
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Audiences: []string{"sandbox-node-api"}, MaxTokenLifetime: time.Hour},
	}, api, dpop.NewFirstVerifier(), servedAs("example.com", "node"), slog.New(slog.NewTextHandler(&logged, nil)))
	require.NoError(t, err)

	token := key.sign(t, stdClaims(clusterIssuer, "system:serviceaccount:team-a:manager", "sandbox-node-api", 10*time.Minute), map[string]any{"kubernetes.io": map[string]any{
		"namespace": "team-a", "serviceaccount": map[string]string{"name": "manager"},
	}})
	_, err = a.Authenticate(bearer(token))
	refused := refusal(t, err)
	assert.Contains(t, refused.Reason, "401 Unauthorized", "the 401 says why the issuer is not known")
	assert.Contains(t, logged.String(), "level=WARN")
	assert.Contains(t, logged.String(), "401 Unauthorized")
	assert.NotContains(t, logged.String(), stranger, "the token is never logged")

	// The same cause is logged once.
	logged.Reset()
	a.issuers[0].(*serviceAccountIssuer).keys.now = func() time.Time { return time.Now().Add(time.Minute) }
	_, err = a.Authenticate(bearer(token))
	refusal(t, err)
	assert.Empty(t, logged.String())
}

// saIssuerSetup is an authenticator over the cluster's issuer read from a fake
// API server, its clock the returned pointer's.
func saIssuerSetup(t *testing.T) (*Authenticator, *fakeAPIServer, signer, *time.Time, *bytes.Buffer) {
	t.Helper()
	key := newSigner(t, "sa")
	f, api := newFakeAPIServer(t, saTestIssuer, key.public())
	var logged bytes.Buffer
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Audiences: []string{"sandbox-node-api"}, MaxTokenLifetime: time.Hour},
	}, api, dpop.NewFirstVerifier(), servedAs("example.com", "node"), slog.New(slog.NewTextHandler(&logged, nil)))
	require.NoError(t, err)
	clock := time.Now()
	a.issuers[0].(*serviceAccountIssuer).keys.now = func() time.Time { return clock }
	a.now = func() time.Time { return clock }
	return a, f, key, &clock, &logged
}

const saTestIssuer = "https://kubernetes.default.svc.cluster.local"

func saToken(t *testing.T, key signer, iss string) string {
	t.Helper()
	return saTokenAt(t, key, iss, time.Now())
}

// saTokenAt is a token issued at at.
func saTokenAt(t *testing.T, key signer, iss string, at time.Time) string {
	t.Helper()
	std := stdClaims(iss, "system:serviceaccount:team-a:manager", "sandbox-node-api", 10*time.Minute)
	std.IssuedAt, std.Expiry = jwt.NewNumericDate(at), jwt.NewNumericDate(at.Add(10*time.Minute))
	std.NotBefore = jwt.NewNumericDate(at)
	return key.sign(t, std, map[string]any{"kubernetes.io": map[string]any{
		"namespace": "team-a", "serviceaccount": map[string]string{"name": "manager"},
	}})
}

func TestServiceAccountIssuer_RetriesRecoversAndLogsAChangedCause(t *testing.T) {
	a, f, key, clock, logged := saIssuerSetup(t)
	token := saToken(t, key, saTestIssuer)

	f.discoveryStatus.Store(http.StatusServiceUnavailable)
	_, err := a.Authenticate(bearer(token))
	assert.Contains(t, refusal(t, err).Reason, "503")
	assert.Equal(t, 1, strings.Count(logged.String(), "level=WARN"))
	require.Equal(t, int32(1), f.discoveryCalls.Load())

	_, err = a.Authenticate(bearer(token))
	refusal(t, err)
	assert.Equal(t, int32(1), f.discoveryCalls.Load(), "no fetch within 10 seconds of a failed first one")

	*clock = clock.Add(11 * time.Second)
	_, err = a.Authenticate(bearer(token))
	refusal(t, err)
	assert.Equal(t, int32(2), f.discoveryCalls.Load(), "the fetch is tried again after 10 seconds")
	assert.Equal(t, 1, strings.Count(logged.String(), "level=WARN"), "the same cause is logged once")

	f.discoveryStatus.Store(http.StatusInternalServerError)
	*clock = clock.Add(11 * time.Second)
	_, err = a.Authenticate(bearer(token))
	refusal(t, err)
	assert.Equal(t, 2, strings.Count(logged.String(), "level=WARN"), "a changed cause is logged again")

	f.discoveryStatus.Store(0)
	*clock = clock.Add(11 * time.Second)
	_, err = a.Authenticate(bearer(token))
	require.NoError(t, err)
	assert.Contains(t, logged.String(), "is read from the API server again")

	// Failing again after a recovery is a new failure, logged.
	f.discoveryStatus.Store(http.StatusInternalServerError)
	*clock = clock.Add(2 * time.Hour)
	_, err = a.Authenticate(bearer(saTokenAt(t, key, saTestIssuer, *clock)))
	require.NoError(t, err, "the keys held still verify")
	assert.Equal(t, 3, strings.Count(logged.String(), "level=WARN"))
}

func TestServiceAccountIssuer_FailedHourlyRefetchKeepsTheKeysAndSaysSo(t *testing.T) {
	a, f, key, clock, logged := saIssuerSetup(t)
	_, err := a.Authenticate(bearer(saToken(t, key, saTestIssuer)))
	require.NoError(t, err)

	f.discoveryStatus.Store(http.StatusServiceUnavailable)
	*clock = clock.Add(2 * time.Hour)
	_, err = a.Authenticate(bearer(saToken(t, key, "https://stranger.example")))
	reason := refusal(t, err).Reason
	assert.Contains(t, reason, "no configured issuer")
	assert.NotContains(t, reason, "not known", "the issuer is known by the keys held")
	assert.Contains(t, logged.String(), "keys held are used")
	assert.NotContains(t, logged.String(), "every ServiceAccount token is refused")
}

func TestFailureKind_IgnoresWhatVariesBetweenTries(t *testing.T) {
	status := func(code int, url string) error {
		return fmt.Errorf("fetch: %w", &statusError{method: "GET", url: url, status: http.StatusText(code), code: code})
	}
	assert.Equal(t, failureKind(status(401, "https://a:1")), failureKind(status(401, "https://b:2")))
	assert.NotEqual(t, failureKind(status(401, "x")), failureKind(status(406, "x")))
	assert.Equal(t, failureKind(&net.OpError{Op: "dial", Err: errors.New("refused 10.0.0.1")}), failureKind(&net.OpError{Op: "dial", Err: errors.New("refused 10.0.0.2")}))
}

func TestOIDCIssuer_JWKSFetchAcceptsAJWKSet(t *testing.T) {
	a, issuer, key := oidcSetup(t, "idp:")
	_, err := a.Authenticate(bearer(key.sign(t, stdClaims(issuer.srv.URL, "alice", "node", time.Minute), nil)))
	require.NoError(t, err)
	assert.Contains(t, issuer.jwksAccept.Load(), "application/jwk-set+json")
}

// certSetup is an authenticator over an X.509 CA source and a SPIFFE trust
// domain read from a file.
func certSetup(t *testing.T) (*Authenticator, *testCA, *testCA) {
	t.Helper()
	dir := t.TempDir()
	corp, spiffe := newTestCA(t, "corp"), newTestCA(t, "spire")
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Enabled: new(false)},
		X509: []X509Source{{
			Name:                 "corp",
			CertificateAuthority: writeFile(t, dir, "corp.pem", certPEM(corp.cert)),
			Username:             X509Username{From: FromCommonName, Prefix: new("corp:")},
		}},
		SPIFFE: []SPIFFESource{{TrustDomain: "example.org", BundleFile: writeFile(t, dir, "bundle.pem", certPEM(spiffe.cert))}},
	}, nil, dpop.NewFirstVerifier(), servedAs("example.com", "node"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	return a, corp, spiffe
}

func TestAuthenticate_ClientCertificates(t *testing.T) {
	a, corp, spire := certSetup(t)
	alice, _ := clientCert(t, corp, "alice")
	caller, err := a.Authenticate(withCerts(bearerless(), alice))
	require.NoError(t, err)
	assert.Equal(t, node.Caller{Name: "corp:alice", Source: "x509", Issuer: "corp"}, without(t, alice.NotAfter, caller))
	assert.True(t, caller.Actor.IsZero(), "a certificate has no act")

	svid, _ := clientCert(t, spire, "", "spiffe://example.org/ns/team-a/sa/manager")
	caller, err = a.Authenticate(withCerts(bearerless(), svid))
	require.NoError(t, err)
	assert.Equal(t, node.Caller{Name: "spiffe://example.org/ns/team-a/sa/manager", Source: "spiffe", Issuer: "example.org"}, without(t, svid.NotAfter, caller))
	assert.True(t, caller.Actor.IsZero(), "a certificate has no act")

	stranger, _ := clientCert(t, newTestCA(t, "other"), "alice")
	serverOnly, _ := corp.issue(t, &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	otherDomain, _ := clientCert(t, spire, "", "spiffe://other.org/x")
	corpWithSPIFFE, _ := clientCert(t, corp, "alice", "spiffe://example.org/x")
	for name, cert := range map[string]*x509.Certificate{
		"another CA":                         stranger,
		"server authentication only":         serverOnly,
		"a trust domain not configured":      otherDomain,
		"a SPIFFE URI the CA source ignores": corpWithSPIFFE,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.Authenticate(withCerts(bearerless(), cert))
			assert.False(t, refusal(t, err).TokenGiven)
		})
	}
}

func bearerless() *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/namespaces/a/sandboxes/b/wake", nil)
}

func TestAuthenticate_ExactlyOneCredential(t *testing.T) {
	a, corp, _ := certSetup(t)
	alice, _ := clientCert(t, corp, "alice")

	_, err := a.Authenticate(withCerts(bearer("anything"), alice))
	assert.True(t, refusal(t, err).TokenGiven, "a certificate and a token together")

	_, err = a.Authenticate(bearerless())
	assert.False(t, refusal(t, err).TokenGiven, "no credential")

	_, err = a.Authenticate(withCerts(bearerless(), alice))
	assert.NoError(t, err, "the certificate alone is the control")
}

func TestKeySet_AFetchUnderWayDoesNotHoldBackACallThatHoldsTheKey(t *testing.T) {
	k1, k2 := newSigner(t, "k1"), newSigner(t, "k2")
	var fetches atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	keys := newKeySet(func(context.Context) (string, jose.JSONWebKeySet, error) {
		if fetches.Add(1) == 1 {
			return "iss", jose.JSONWebKeySet{Keys: []jose.JSONWebKey{k1.public()}}, nil
		}
		started <- struct{}{}
		<-release
		return "iss", jose.JSONWebKeySet{Keys: []jose.JSONWebKey{k1.public(), k2.public()}}, nil
	})
	clock := time.Now()
	keys.now = func() time.Time { return clock }
	_, err := keys.keysFor(t.Context(), "k1")
	require.NoError(t, err)
	clock = clock.Add(2 * time.Hour)

	refetch := make(chan error, 1)
	go func() { _, _, err := keys.current(t.Context()); refetch <- err }()
	<-started

	held := make(chan error, 1)
	go func() { _, err := keys.keysFor(t.Context(), "k1"); held <- err }()
	select {
	case err := <-held:
		require.NoError(t, err, "a key the set holds is answered while the hourly refetch is under way")
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("a call that holds the key waited for the fetch under way")
	}

	// The control: a call that needs the new key waits for the same fetch, and no second one is made.
	unknown := make(chan error, 1)
	go func() { _, err := keys.keysFor(t.Context(), "k2"); unknown <- err }()
	select {
	case err := <-unknown:
		t.Fatalf("a call for an unknown key answered before the fetch ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-refetch)
	require.NoError(t, <-unknown)
	assert.Equal(t, int32(2), fetches.Load())
}

func TestKeySet_ACallThatGivesUpDoesNotFailTheCallsWaitingOnItsFetch(t *testing.T) {
	k1 := newSigner(t, "k1")
	started, release := make(chan struct{}), make(chan struct{})
	keys := newKeySet(func(ctx context.Context) (string, jose.JSONWebKeySet, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return "", jose.JSONWebKeySet{}, ctx.Err()
		}
		return "iss", jose.JSONWebKeySet{Keys: []jose.JSONWebKey{k1.public()}}, nil
	})

	first, giveUp := context.WithCancel(t.Context())
	starter := make(chan error, 1)
	go func() { _, err := keys.keysFor(first, "k1"); starter <- err }()
	<-started
	waiter := make(chan error, 1)
	go func() { _, err := keys.keysFor(t.Context(), "k1"); waiter <- err }()
	giveUp()
	require.ErrorIs(t, <-starter, context.Canceled, "the call that gave up ends")
	select {
	case err := <-waiter:
		t.Fatalf("the waiting call ended with the one that gave up: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-waiter, "the waiting call gets the keys of the fetch the first call started")
	_, err := keys.keysFor(t.Context(), "k1")
	assert.NoError(t, err, "the keys are held for the calls after it")
}

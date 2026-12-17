package nodeauth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/node"
)

func bearer(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/namespaces/a/sandboxes/b/wake", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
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

// oidcSetup is an authenticator over one fake OIDC issuer.
func oidcSetup(t *testing.T, groupsPrefix string) (*Authenticator, *fakeIssuer, signer) {
	t.Helper()
	key := newSigner(t, "k1")
	issuer := newFakeIssuer(t, key.public())
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Enabled: ptr(false)},
		JWT: []JWTIssuer{{
			Issuer: Issuer{URL: issuer.srv.URL, Audiences: []string{"node"}, CertificateAuthority: issuer.caFile},
			ClaimMappings: ClaimMappings{
				Username: PrefixedClaim{Claim: "sub", Prefix: ptr("idp:")},
				Groups:   &PrefixedClaim{Claim: "groups", Prefix: ptr(groupsPrefix)},
				Extra:    []ExtraClaim{{Key: "example.com/team", Claim: "team"}},
			},
			MaxTokenLifetime: time.Hour,
		}},
	}, nil, slog.New(slog.DiscardHandler))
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
	}, caller)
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
		ServiceAccount: ServiceAccountIssuer{Audiences: []string{"mvmd-node-api"}, MaxTokenLifetime: time.Hour},
	}, api, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	claims := stdClaims(clusterIssuer, "system:serviceaccount:team-a:manager", "mvmd-node-api", 10*time.Minute)
	claims.ID = "jti-1"
	token := key.sign(t, claims, map[string]any{"kubernetes.io": map[string]any{
		"namespace":      "team-a",
		"serviceaccount": map[string]string{"name": "manager", "uid": "sa-uid"},
		"pod":            map[string]string{"name": "manager-0", "uid": "pod-uid"},
		"node":           map[string]string{"name": "node-1", "uid": "node-uid"},
	}})
	caller, err := a.Authenticate(bearer(token))
	require.NoError(t, err)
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
	}, caller)

	wrongAudience := key.sign(t, stdClaims(clusterIssuer, "system:serviceaccount:team-a:manager", "kubernetes", 10*time.Minute), map[string]any{"kubernetes.io": map[string]any{
		"namespace": "team-a", "serviceaccount": map[string]string{"name": "manager"},
	}})
	_, err = a.Authenticate(bearer(wrongAudience))
	refusal(t, err)
}

// certSetup is an authenticator over an X.509 CA source and a SPIFFE trust
// domain read from a file.
func certSetup(t *testing.T) (*Authenticator, *testCA, *testCA) {
	t.Helper()
	dir := t.TempDir()
	corp, spiffe := newTestCA(t, "corp"), newTestCA(t, "spire")
	a, err := NewAuthenticator(t.Context(), Authentication{
		ServiceAccount: ServiceAccountIssuer{Enabled: ptr(false)},
		X509: []X509Source{{
			Name:                 "corp",
			CertificateAuthority: writeFile(t, dir, "corp.pem", certPEM(corp.cert)),
			Username:             X509Username{From: FromCommonName, Prefix: ptr("corp:")},
		}},
		SPIFFE: []SPIFFESource{{TrustDomain: "example.org", BundleFile: writeFile(t, dir, "bundle.pem", certPEM(spiffe.cert))}},
	}, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	return a, corp, spiffe
}

func TestAuthenticate_ClientCertificates(t *testing.T) {
	a, corp, spire := certSetup(t)
	alice, _ := clientCert(t, corp, "alice")
	caller, err := a.Authenticate(withCerts(bearerless(), alice))
	require.NoError(t, err)
	assert.Equal(t, node.Caller{Name: "corp:alice", Source: "x509", Issuer: "corp"}, caller)

	svid, _ := clientCert(t, spire, "", "spiffe://example.org/ns/team-a/sa/manager")
	caller, err = a.Authenticate(withCerts(bearerless(), svid))
	require.NoError(t, err)
	assert.Equal(t, node.Caller{Name: "spiffe://example.org/ns/team-a/sa/manager", Source: "spiffe", Issuer: "example.org"}, caller)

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

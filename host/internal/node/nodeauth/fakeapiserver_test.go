package nodeauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

// fakeAPIServer is the parts of a Kubernetes API server the node agent
// calls: the ServiceAccount issuer's discovery and keys, SubjectAccessReview
// and TokenRequest. It answers only the node agent's own token.
type fakeAPIServer struct {
	srv    *httptest.Server
	issuer string
	keys   jose.JSONWebKeySet
	// allow decides a SubjectAccessReview; nil answers 500.
	allow     func(review sarBody) bool
	reviews   []sarBody
	sarCalls  atomic.Int32
	tokenAuds []string
	// nodeToken is the node agent's own token, the only one answered.
	nodeToken string
	mu        sync.Mutex
}

func newFakeAPIServer(t *testing.T, issuer string, keys ...jose.JSONWebKey) (*fakeAPIServer, *APIServer) {
	t.Helper()
	f := &fakeAPIServer{issuer: issuer, keys: jose.JSONWebKeySet{Keys: keys}}
	// The node agent's own token names its ServiceAccount; the fake only
	// compares it, so it is signed by a key of its own.
	f.nodeToken = newSigner(t, "self").sign(t, stdClaims(issuer, "system:serviceaccount:mvmd:mvm-node", "https://kubernetes.default.svc", time.Hour), nil)
	mux := http.NewServeMux()
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.nodeToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.issuer, "jwks_uri": f.issuer + "/openid/v1/jwks"})
	})
	mux.HandleFunc("GET /openid/v1/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(f.keys)
	})
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/subjectaccessreviews", func(w http.ResponseWriter, r *http.Request) {
		f.sarCalls.Add(1)
		var review sarBody
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.reviews = append(f.reviews, review)
		allow := f.allow
		f.mu.Unlock()
		if allow == nil {
			http.Error(w, "etcd is down", http.StatusInternalServerError)
			return
		}
		review.Status = &sarStatus{Allowed: allow(review)}
		_ = json.NewEncoder(w).Encode(review)
	})
	mux.HandleFunc("POST /api/v1/namespaces/mvmd/serviceaccounts/mvm-node/token", func(w http.ResponseWriter, r *http.Request) {
		var req tokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.tokenAuds = append(f.tokenAuds, req.Spec.Audiences...)
		f.mu.Unlock()
		req.Status.Token = "requested-for-" + req.Spec.Audiences[0]
		req.Status.ExpirationTimestamp = time.Now().Add(10 * time.Minute)
		_ = json.NewEncoder(w).Encode(req)
	})
	dir := t.TempDir()
	ca := writeFile(t, dir, "ca.crt", certPEM(f.srv.Certificate()))
	tokenFile := writeFile(t, dir, "token", []byte(f.nodeToken+"\n"))
	api, err := NewAPIServer(f.srv.URL, ca, tokenFile, "mvmd")
	require.NoError(t, err)
	return f, api
}

func (f *fakeAPIServer) setAllow(allow func(sarBody) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allow = allow
}

package nodeauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

// fakeAPIServer is the parts of a Kubernetes API server the node agent
// calls: the ServiceAccount issuer's discovery and keys, SubjectAccessReview,
// TokenRequest and a Sandbox's metadata. It answers only the node agent's
// own token.
type fakeAPIServer struct {
	srv    *httptest.Server
	issuer string
	keys   jose.JSONWebKeySet
	// allow decides a SubjectAccessReview; nil answers 500.
	allow     func(review sarBody) bool
	reviews   []sarBody
	sarCalls  atomic.Int32
	tokenAuds []string
	// discoveryStatus, when not 0, answers every discovery request instead;
	// discoveryCalls counts them.
	discoveryStatus atomic.Int32
	discoveryCalls  atomic.Int32
	// nodeToken is the node agent's own token, the only one answered.
	nodeToken string
	// sandboxes holds each Sandbox's labels by namespace/name; one not held
	// is answered 404. sandboxStatus, when set, answers every read instead.
	sandboxes     map[string]map[string]string
	sandboxStatus int
	sandboxReads  []*http.Request
	mu            sync.Mutex
}

func newFakeAPIServer(t *testing.T, issuer string, keys ...jose.JSONWebKey) (*fakeAPIServer, *APIServer) {
	t.Helper()
	f := &fakeAPIServer{issuer: issuer, keys: jose.JSONWebKeySet{Keys: keys}, sandboxes: map[string]map[string]string{}}
	// The node agent's own token names its ServiceAccount; the fake only
	// compares it, so it is signed by a key of its own.
	f.nodeToken = newSigner(t, "self").sign(t, stdClaims(issuer, "system:serviceaccount:micad:mica-node", "https://kubernetes.default.svc", time.Hour), nil)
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
		f.discoveryCalls.Add(1)
		if status := int(f.discoveryStatus.Load()); status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.issuer, "jwks_uri": f.issuer + "/openid/v1/jwks"})
	})
	// The real endpoint serves application/jwk-set+json alone.
	mux.HandleFunc("GET /openid/v1/jwks", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "application/jwk-set+json") {
			http.Error(w, `{"kind":"Status","reason":"NotAcceptable"}`, http.StatusNotAcceptable)
			return
		}
		w.Header().Set("Content-Type", "application/jwk-set+json")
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
	mux.HandleFunc("POST /api/v1/namespaces/mica/serviceaccounts/mica-node/token", func(w http.ResponseWriter, r *http.Request) {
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
	mux.HandleFunc("GET /apis/agents.x-k8s.io/v1beta1/namespaces/{namespace}/sandboxes/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.sandboxReads = append(f.sandboxReads, r)
		labels, ok := f.sandboxes[r.PathValue("namespace")+"/"+r.PathValue("name")]
		status := f.sandboxStatus
		f.mu.Unlock()
		switch {
		case status != 0:
			http.Error(w, http.StatusText(status), status)
		case !ok:
			http.Error(w, `{"kind":"Status","reason":"NotFound"}`, http.StatusNotFound)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind": "PartialObjectMetadata", "apiVersion": "meta.k8s.io/v1",
				"metadata": map[string]any{"name": r.PathValue("name"), "namespace": r.PathValue("namespace"), "labels": labels},
			})
		}
	})
	dir := t.TempDir()
	ca := writeFile(t, dir, "ca.crt", certPEM(f.srv.Certificate()))
	tokenFile := writeFile(t, dir, "token", []byte(f.nodeToken+"\n"))
	api, err := NewAPIServer(f.srv.URL, ca, tokenFile, "micad")
	require.NoError(t, err)
	return f, api
}

func (f *fakeAPIServer) setAllow(allow func(sarBody) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allow = allow
}

// setSandbox sets the labels of the Sandbox namespace/name; nil removes it.
func (f *fakeAPIServer) setSandbox(namespace, name string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if labels == nil {
		delete(f.sandboxes, namespace+"/"+name)
		return
	}
	f.sandboxes[namespace+"/"+name] = labels
}

// setSandboxStatus makes every Sandbox read answer status; 0 undoes it.
func (f *fakeAPIServer) setSandboxStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sandboxStatus = status
}

// sandboxReadCount answers how many Sandbox reads were made.
func (f *fakeAPIServer) sandboxReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sandboxReads)
}

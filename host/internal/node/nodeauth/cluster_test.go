package nodeauth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/nodeapi"
)

// fakeCluster answers a Pod and a Sandbox, and records each patch with its
// media type; a patch whose resourceVersion is not "7" is a conflict.
type fakeCluster struct {
	mu      sync.Mutex
	patches []recordedPatch
}

type recordedPatch struct {
	path, contentType string
	body              map[string]any
}

func newClusterAPI(t *testing.T) (*fakeCluster, *APIServer) {
	t.Helper()
	f := &fakeCluster{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces/team-a/pods/ws-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"uid":"uid-1"},"spec":{"containers":[{"name":"ws","envFrom":[{"secretRef":{"name":"s"}}]}]}}`)
	})
	mux.HandleFunc("GET /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"7","annotations":{"a":"b"}},"status":{"conditions":[{"type":"Ready","status":"True","reason":"R","message":"","lastTransitionTime":"2026-12-17T00:00:00Z"}]}}`)
	})
	patch := func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		f.mu.Lock()
		f.patches = append(f.patches, recordedPatch{path: r.URL.Path, contentType: r.Header.Get("Content-Type"), body: body})
		f.mu.Unlock()
		if body["metadata"].(map[string]any)["resourceVersion"] != "7" {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"8"}}`)
	}
	mux.HandleFunc("PATCH /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1", patch)
	mux.HandleFunc("PATCH /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1/status", patch)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "mvmd")
	require.NoError(t, err)
	return f, api
}

var ws1 = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}

func TestAPIServer_ReadsAPodAndASandbox(t *testing.T) {
	_, api := newClusterAPI(t)
	pod, err := api.Pod(t.Context(), "team-a", "ws-1")
	require.NoError(t, err)
	assert.Equal(t, "uid-1", pod.UID)
	require.Len(t, pod.Spec.Containers, 1)
	assert.Equal(t, "s", pod.Spec.Containers[0].EnvFrom[0].SecretRef.Name)

	_, err = api.Pod(t.Context(), "team-a", "other")
	assert.ErrorIs(t, err, node.ErrPodNotFound)

	obj, err := api.Sandbox(t.Context(), ws1)
	require.NoError(t, err)
	assert.Equal(t, "7", obj.ResourceVersion)
	assert.Equal(t, map[string]string{"a": "b"}, obj.Annotations)
	require.Len(t, obj.Conditions, 1)
	assert.Equal(t, "Ready", obj.Conditions[0].Type)

	_, err = api.Sandbox(t.Context(), nodeapi.Sandbox{Namespace: "team-a", Name: "other"})
	assert.ErrorIs(t, err, node.ErrSandboxNotFound)
}

func TestAPIServer_WritesByMergePatchAgainstTheVersionRead(t *testing.T) {
	f, api := newClusterAPI(t)
	endpoint := "https://10.0.0.5:7443"
	rv, err := api.SetAnnotation(t.Context(), ws1, "7", node.AnnotationNodeEndpoint, &endpoint)
	require.NoError(t, err)
	assert.Equal(t, "8", rv)
	_, err = api.SetAnnotation(t.Context(), ws1, "7", node.AnnotationNodeEndpoint, nil)
	require.NoError(t, err)
	_, err = api.SetConditions(t.Context(), ws1, "7", []metav1.Condition{{Type: node.ConditionGuestReady, Status: metav1.ConditionTrue, Reason: "GuestReady"}})
	require.NoError(t, err)
	_, err = api.SetConditions(t.Context(), ws1, "6", nil)
	assert.ErrorIs(t, err, node.ErrSandboxConflict)

	require.Len(t, f.patches, 4)
	for _, p := range f.patches {
		assert.Equal(t, "application/merge-patch+json", p.contentType)
	}
	assert.Equal(t, map[string]any{node.AnnotationNodeEndpoint: endpoint}, f.patches[0].body["metadata"].(map[string]any)["annotations"])
	assert.Equal(t, map[string]any{node.AnnotationNodeEndpoint: nil}, f.patches[1].body["metadata"].(map[string]any)["annotations"], "a null removes the annotation")
	assert.Equal(t, "/apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1/status", f.patches[2].path)
	conditions := f.patches[2].body["status"].(map[string]any)["conditions"].([]any)
	assert.Equal(t, node.ConditionGuestReady, conditions[0].(map[string]any)["type"])
}

package nodeauth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

func newSnapshotAPI(t *testing.T) (*fakeCluster, *APIServer) {
	t.Helper()
	f := &fakeCluster{}
	mux := http.NewServeMux()
	const base = "/apis/mvmd.garam.sh/v1alpha1"
	mux.HandleFunc("GET "+base+"/sandboxsnapshots", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "500", r.URL.Query().Get("limit"))
		if r.URL.Query().Get("continue") == "" {
			_, _ = io.WriteString(w, `{"metadata":{"continue":"page-2"},"items":[{"metadata":{"namespace":"team-a","name":"one"},"spec":{"sandboxName":"ws-1"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"namespace":"team-b","name":"two"},"spec":{"sandboxName":"ws-2"},"status":{"node":"n1","digest":"sha256:aa"}}]}`)
	})
	mux.HandleFunc("GET "+base+"/namespaces/team-a/sandboxsnapshots/one", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"namespace":"team-a","name":"one","resourceVersion":"7","finalizers":["mvmd.garam.sh/snapshot"]},"spec":{"sandboxName":"ws-1"}}`)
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
	mux.HandleFunc("PATCH "+base+"/namespaces/team-a/sandboxsnapshots/one", patch)
	mux.HandleFunc("PATCH "+base+"/namespaces/team-a/sandboxsnapshots/one/status", patch)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "mvmd")
	require.NoError(t, err)
	return f, api
}

func TestAPIServer_ListsSandboxSnapshotsOfEveryNamespacePageByPage(t *testing.T) {
	_, api := newSnapshotAPI(t)
	all, err := api.SandboxSnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "ws-1", all[0].Spec.SandboxName)
	assert.Equal(t, "team-b", all[1].Namespace)
	assert.Equal(t, "n1", all[1].Status.Node)

	snap, err := api.SandboxSnapshot(t.Context(), "team-a", "one")
	require.NoError(t, err)
	assert.True(t, snap.HasFinalizer())
	_, err = api.SandboxSnapshot(t.Context(), "team-a", "other")
	assert.ErrorIs(t, err, node.ErrSnapshotNotFound)
}

func TestAPIServer_WritesASandboxSnapshotAgainstTheVersionRead(t *testing.T) {
	f, api := newSnapshotAPI(t)
	snap := &workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "one", ResourceVersion: "7"}}
	rv, err := api.SetSnapshotFinalizers(t.Context(), snap, nil)
	require.NoError(t, err)
	assert.Equal(t, "8", rv)
	snap.Status.Node = "n1"
	snap.Status.Conditions = []metav1.Condition{{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken}}
	_, err = api.SetSnapshotStatus(t.Context(), snap)
	require.NoError(t, err)
	snap.ResourceVersion = "6"
	_, err = api.SetSnapshotStatus(t.Context(), snap)
	assert.ErrorIs(t, err, node.ErrSnapshotConflict)

	require.Len(t, f.patches, 3)
	assert.Equal(t, "application/merge-patch+json", f.patches[0].contentType)
	assert.Equal(t, []any{}, f.patches[0].body["metadata"].(map[string]any)["finalizers"], "an empty list takes every finalizer off")
	assert.Equal(t, "/apis/mvmd.garam.sh/v1alpha1/namespaces/team-a/sandboxsnapshots/one/status", f.patches[1].path)
	assert.Equal(t, "n1", f.patches[1].body["status"].(map[string]any)["node"])
}

// NodeExists is false only for a Node the API server answers 404; a held
// Node is true, and any other failure is an error, never false, so a node
// that cannot be read is not taken as gone.
func TestNodeExistsIsFalseOnlyForANotFoundNode(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes/held", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	mux.HandleFunc("GET /api/v1/nodes/gone", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
	})
	mux.HandleFunc("GET /api/v1/nodes/forbidden", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	api := newNodeAPI(t, mux)

	held, err := api.NodeExists(t.Context(), "held")
	require.NoError(t, err)
	assert.True(t, held)
	gone, err := api.NodeExists(t.Context(), "gone")
	require.NoError(t, err)
	assert.False(t, gone)
	_, err = api.NodeExists(t.Context(), "forbidden")
	assert.ErrorContains(t, err, "403")
}

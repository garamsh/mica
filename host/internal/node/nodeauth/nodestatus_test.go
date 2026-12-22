package nodeauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/host/internal/nodecheck"
	"github.com/garamsh/mica/lib/nodeapi"
)

func TestNodeStateReadsTheRuntimeAndTheCondition(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes/node-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":{"nodeInfo":{"containerRuntimeVersion":"containerd://2.1.4"},
			"runtimeHandlers":[{"name":"runc"},{"name":"mica-light"}],
			"conditions":[{"type":"Ready","status":"True"},{"type":"mica.garam.sh/NodeReady","status":"False","reason":"RequirementsNotMet","lastTransitionTime":"2026-12-17T09:00:00Z"}]}}`)
	})
	api := newNodeAPI(t, mux)

	state, err := api.NodeState(context.Background(), "node-1", nodecheck.ConditionType)

	require.NoError(t, err)
	assert.Equal(t, nodecheck.Runtime{Version: "containerd://2.1.4", Handlers: []string{"runc", "mica-light"}}, state.Runtime)
	require.NotNil(t, state.Condition)
	assert.Equal(t, corev1.ConditionFalse, state.Condition.Status)
	assert.Equal(t, time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), state.Condition.LastTransitionTime.UTC())
}

func TestNodeStateAnswersNoConditionTheNodeDoesNotHold(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes/node-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":{"nodeInfo":{"containerRuntimeVersion":"containerd://2.1.4"},"conditions":[{"type":"Ready","status":"True"}]}}`)
	})
	api := newNodeAPI(t, mux)

	state, err := api.NodeState(context.Background(), "node-1", nodecheck.ConditionType)

	require.NoError(t, err)
	assert.Nil(t, state.Condition)
	assert.Empty(t, state.Runtime.Handlers)
}

func TestSetNodeConditionPatchesTheStatusByStrategicMerge(t *testing.T) {
	var contentType string
	var body map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/v1/nodes/node-1/status", func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = io.WriteString(w, `{}`)
	})
	api := newNodeAPI(t, mux)
	at := metav1.NewTime(time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC))

	err := api.SetNodeCondition(context.Background(), "node-1", corev1.NodeCondition{
		Type: nodecheck.ConditionType, Status: corev1.ConditionTrue, Reason: nodecheck.ReasonMet,
		Message: "met", LastHeartbeatTime: at, LastTransitionTime: at,
	})

	require.NoError(t, err)
	assert.Equal(t, "application/strategic-merge-patch+json", contentType)
	assert.Equal(t, map[string]any{"status": map[string]any{"conditions": []any{map[string]any{
		"type": "mica.garam.sh/NodeReady", "status": "True", "reason": "RequirementsMet", "message": "met",
		"lastHeartbeatTime": "2026-12-17T09:00:00Z", "lastTransitionTime": "2026-12-17T09:00:00Z",
	}}}}, body)
}

func TestSetNodeAnnotationPatchesOneAnnotationThroughTheStatus(t *testing.T) {
	var contentType string
	var body map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/v1/nodes/node-1/status", func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = io.WriteString(w, `{}`)
	})

	require.NoError(t, newNodeAPI(t, mux).SetNodeAnnotation(context.Background(), "node-1", "mica.garam.sh/vmms", "{}"))
	assert.Equal(t, "application/strategic-merge-patch+json", contentType)
	assert.Equal(t, map[string]any{"metadata": map[string]any{"annotations": map[string]any{"mica.garam.sh/vmms": "{}"}}}, body)
}

func TestSetNodeConditionReturnsARefusal(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/v1/nodes/node-1/status", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	api := newNodeAPI(t, mux)

	err := api.SetNodeCondition(context.Background(), "node-1", corev1.NodeCondition{Type: nodecheck.ConditionType})

	require.ErrorContains(t, err, "403")
}

func newNodeAPI(t *testing.T, mux *http.ServeMux) *APIServer {
	t.Helper()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "micad")
	require.NoError(t, err)
	return api
}

func TestRecordNodeEventCreatesANormalEventOnTheNode(t *testing.T) {
	var body corev1.Event
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/namespaces/default/events", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	})
	api := newNodeAPI(t, mux)

	err := api.RecordNodeEvent(context.Background(), "node-1", "Reclaimed", "reclaimed the Machine m")

	require.NoError(t, err)
	assert.Equal(t, "node-1.", body.GenerateName)
	assert.Equal(t, corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: "node-1", UID: "node-1"}, body.InvolvedObject)
	assert.Equal(t, corev1.EventTypeNormal, body.Type)
	assert.Equal(t, "Reclaimed", body.Reason)
	assert.Equal(t, "reclaimed the Machine m", body.Message)
	assert.Equal(t, corev1.EventSource{Component: "mica-node", Host: "node-1"}, body.Source)
	assert.Equal(t, int32(1), body.Count)
}

func TestRecordNodeWarningCreatesAWarningEventOnTheNode(t *testing.T) {
	var body corev1.Event
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/namespaces/default/events", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	})
	api := newNodeAPI(t, mux)

	err := api.RecordNodeWarning(context.Background(), "node-1", "ShimEndsVMsAtRestart", "the shim is of v0.1.0-dev.9")

	require.NoError(t, err)
	assert.Equal(t, corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: "node-1", UID: "node-1"}, body.InvolvedObject)
	assert.Equal(t, corev1.EventTypeWarning, body.Type)
	assert.Equal(t, "ShimEndsVMsAtRestart", body.Reason)
	assert.Equal(t, "the shim is of v0.1.0-dev.9", body.Message)
}

func TestRecordSandboxEventCreatesAnEventOnTheSandboxInItsNamespace(t *testing.T) {
	var body corev1.Event
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/namespaces/team-a/events", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	})
	api := newNodeAPI(t, mux)

	err := api.RecordSandboxEvent(context.Background(), nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}, "sb-uid", "SuspendSnapshotFailed", "the Pod is not ended", true)

	require.NoError(t, err)
	assert.Equal(t, "ws-1.", body.GenerateName)
	assert.Equal(t, "team-a", body.Namespace)
	assert.Equal(t, corev1.ObjectReference{APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Namespace: "team-a", Name: "ws-1", UID: "sb-uid"}, body.InvolvedObject)
	assert.Equal(t, corev1.EventTypeWarning, body.Type)
	assert.Equal(t, "SuspendSnapshotFailed", body.Reason)
}

func TestRecordPodEventCreatesAnEventOnThePodInItsNamespace(t *testing.T) {
	var body corev1.Event
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/namespaces/team-a/events", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	})
	api := newNodeAPI(t, mux)

	err := api.RecordPodEvent(context.Background(), "team-a", "ws-1", "pod-uid", "SuspendSnapshotDiscarded", "not restored", true)

	require.NoError(t, err)
	assert.Equal(t, "team-a", body.Namespace)
	assert.Equal(t, corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: "team-a", Name: "ws-1", UID: "pod-uid"}, body.InvolvedObject)
	assert.Equal(t, corev1.EventTypeWarning, body.Type)
	assert.Equal(t, "SuspendSnapshotDiscarded", body.Reason)
}

// The controller's release is the annotation on a RuntimeClass; a RuntimeClass
// without it, or not there, is no release.
func TestControllerReleaseReadsTheRuntimeClassAnnotation(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/node.k8s.io/v1/runtimeclasses/mica-light", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"name":"mica-light","annotations":{"mica.garam.sh/controller-release":"v0.3.0"}}}`)
	})
	mux.HandleFunc("GET /apis/node.k8s.io/v1/runtimeclasses/mica-computer", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"name":"mica-computer"}}`)
	})
	mux.HandleFunc("GET /apis/node.k8s.io/v1/runtimeclasses/other", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"kind":"Status","code":404}`)
	})
	api := newNodeAPI(t, mux)

	r, err := api.ControllerRelease(context.Background(), "mica-light")
	require.NoError(t, err)
	assert.Equal(t, "v0.3.0", r)
	for _, name := range []string{"mica-computer", "other"} {
		r, err := api.ControllerRelease(context.Background(), name)
		require.NoError(t, err, name)
		assert.Empty(t, r, name)
	}
}

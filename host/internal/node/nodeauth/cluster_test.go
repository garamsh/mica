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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/nodeapi"
)

// fakeCluster answers a Pod and a Sandbox, and records each patch with its
// media type; a metadata patch whose resourceVersion is not "7" is a
// conflict, and a resize of ws-2 is refused as a resize the kubelet cannot
// take in place.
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
		_, _ = io.WriteString(w, `{"metadata":{"uid":"uid-1"},"spec":{"containers":[{"name":"ws","envFrom":[{"secretRef":{"name":"s"}}]}]},"status":{"conditions":[{"type":"PodResizePending","status":"True","reason":"Deferred"}]}}`)
	})
	mux.HandleFunc("GET /api/v1/namespaces/team-a/serviceaccounts/robot", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"name":"robot"},"imagePullSecrets":[{"name":"acct"},{"name":"other"}]}`)
	})
	mux.HandleFunc("GET /api/v1/namespaces/team-a/secrets/acct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"name":"acct"},"type":"kubernetes.io/dockerconfigjson","data":{".dockerconfigjson":"eyJhdXRocyI6e319"}}`)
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
		if metadata, ok := body["metadata"].(map[string]any); ok && metadata["resourceVersion"] != "7" {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"8"}}`)
	}
	mux.HandleFunc("PATCH /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1", patch)
	mux.HandleFunc("PATCH /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1/status", patch)
	mux.HandleFunc("PATCH /api/v1/namespaces/team-a/pods/ws-1/resize", patch)
	mux.HandleFunc("PATCH /api/v1/namespaces/team-a/pods/ws-2/resize", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "pod updates may not change fields other than resources", http.StatusUnprocessableEntity)
	})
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
	require.Len(t, pod.Status.Conditions, 1)
	assert.Equal(t, corev1.PodReasonDeferred, pod.Status.Conditions[0].Reason, "a resize's progress is read from the Pod's status")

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

func TestAPIServer_ResizesAPodsMemoryInPlace(t *testing.T) {
	f, api := newClusterAPI(t)
	require.NoError(t, api.ResizeMemory(t.Context(), "team-a", "ws-1", "ws", resource.MustParse("16Mi")))
	require.Len(t, f.patches, 1)
	p := f.patches[0]
	assert.Equal(t, "/api/v1/namespaces/team-a/pods/ws-1/resize", p.path)
	assert.Equal(t, "application/strategic-merge-patch+json", p.contentType, "the container list merges by name")
	assert.Equal(t, map[string]any{"containers": []any{map[string]any{
		"name":      "ws",
		"resources": map[string]any{"requests": map[string]any{"memory": "16Mi"}},
	}}}, p.body["spec"])

	err := api.ResizeMemory(t.Context(), "team-a", "ws-2", "ws", resource.MustParse("16Mi"))
	assert.ErrorIs(t, err, node.ErrResizeRefused)
	err = api.ResizeMemory(t.Context(), "team-a", "other", "ws", resource.MustParse("16Mi"))
	assert.ErrorIs(t, err, node.ErrPodNotFound)
}

func TestAPIServer_SuspendsASandbox(t *testing.T) {
	f, api := newClusterAPI(t)
	require.NoError(t, api.SuspendSandbox(t.Context(), ws1))
	require.Len(t, f.patches, 1)
	assert.Equal(t, "/apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1", f.patches[0].path)
	assert.Equal(t, "application/merge-patch+json", f.patches[0].contentType)
	assert.Equal(t, map[string]any{"operatingMode": "Suspended"}, f.patches[0].body["spec"])

	err := api.SuspendSandbox(t.Context(), nodeapi.Sandbox{Namespace: "team-a", Name: "other"})
	assert.ErrorIs(t, err, node.ErrSandboxNotFound)
}

func TestSandboxTemplateReadsItsAnnotationsAndGeneration(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxtemplates/base", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"generation":3,"annotations":{"sandbox.garam.sh/template-snapshot":"true"}}}`)
	})
	api := newNodeAPI(t, mux)

	tmpl, err := api.SandboxTemplate(t.Context(), "team-a", "base")
	require.NoError(t, err)
	assert.Equal(t, node.TemplateObject{Annotations: map[string]string{"sandbox.garam.sh/template-snapshot": "true"}, Generation: 3}, tmpl)

	_, err = api.SandboxTemplate(t.Context(), "team-a", "gone")
	assert.ErrorIs(t, err, node.ErrTemplateNotFound)
}

func TestAPIServer_ReadsASandboxsOperatingModeAndRequiredNodeTerms(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"7","deletionTimestamp":"2026-12-19T00:00:00Z"},"spec":{"operatingMode":"Suspended","podTemplate":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["n1"]}]}]}}}}}}}`)
	})
	mux.HandleFunc("GET /apis/agents.x-k8s.io/v1beta1/namespaces/team-a/sandboxes/ws-2", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"3"},"spec":{"podTemplate":{"spec":{}}}}`)
	})
	api := newNodeAPI(t, mux)

	obj, err := api.Sandbox(t.Context(), ws1)
	require.NoError(t, err)
	assert.Equal(t, "Suspended", obj.OperatingMode)
	assert.True(t, obj.Deleting)
	assert.Equal(t, []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"n1"}}}}}, obj.NodeSelectorTerms)

	obj, err = api.Sandbox(t.Context(), nodeapi.Sandbox{Namespace: "team-a", Name: "ws-2"})
	require.NoError(t, err)
	assert.Empty(t, obj.OperatingMode)
	assert.False(t, obj.Deleting)
	assert.Nil(t, obj.NodeSelectorTerms, "the control: a podTemplate with no affinity has no terms")
}

func TestAPIServer_SetsAndRemovesTheRequiredNodeTermsAgainstTheVersionRead(t *testing.T) {
	f, api := newClusterAPI(t)
	terms := []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"n1"}}}}}
	rv, err := api.SetNodeSelectorTerms(t.Context(), ws1, "7", terms)
	require.NoError(t, err)
	assert.Equal(t, "8", rv)
	_, err = api.SetNodeSelectorTerms(t.Context(), ws1, "7", nil)
	require.NoError(t, err)
	_, err = api.SetNodeSelectorTerms(t.Context(), ws1, "6", terms)
	assert.ErrorIs(t, err, node.ErrSandboxConflict)

	require.Len(t, f.patches, 3)
	nodeAffinity := func(p recordedPatch) map[string]any {
		return p.body["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)
	}
	assert.Equal(t, "application/merge-patch+json", f.patches[0].contentType)
	assert.Equal(t, map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchFields": []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{"n1"}}}}}}, nodeAffinity(f.patches[0])["requiredDuringSchedulingIgnoredDuringExecution"])
	required, ok := nodeAffinity(f.patches[1])["requiredDuringSchedulingIgnoredDuringExecution"]
	assert.True(t, ok)
	assert.Nil(t, required, "a null removes the requirement")
	assert.Len(t, nodeAffinity(f.patches[0]), 1, "the rest of the node affinity is left alone")
}

func TestAPIServer_ReadsAnImagePullSecretByNameAndAServiceAccountsNames(t *testing.T) {
	_, api := newClusterAPI(t)
	names, err := api.ServiceAccountPullSecrets(t.Context(), "team-a", "robot")
	require.NoError(t, err)
	assert.Equal(t, []string{"acct", "other"}, names)
	_, err = api.ServiceAccountPullSecrets(t.Context(), "team-a", "none")
	assert.ErrorIs(t, err, node.ErrPullSecretNotFound)

	secret, err := api.PullSecret(t.Context(), "team-a", "acct")
	require.NoError(t, err)
	assert.Equal(t, corev1.SecretTypeDockerConfigJson, secret.Type)
	assert.Equal(t, `{"auths":{}}`, string(secret.Data[corev1.DockerConfigJsonKey]), "the data is decoded")
	_, err = api.PullSecret(t.Context(), "team-a", "none")
	assert.ErrorIs(t, err, node.ErrPullSecretNotFound)
}

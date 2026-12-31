package webhook_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mica/controller/internal/podcheck"
	"github.com/garamsh/mica/controller/internal/snapshotref"
	"github.com/garamsh/mica/controller/internal/webhook"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// snapshotReader holds one ready SandboxSnapshot, team-a/snap on node-1, and the Sandboxes
// team-a/bot and team-a/restored, the second created from it.
type snapshotReader struct{ err error }

func (r snapshotReader) SandboxSnapshot(_ context.Context, namespace, name string) (*workspaceapi.SandboxSnapshot, error) {
	if r.err != nil {
		return nil, r.err
	}
	if namespace != "team-a" || name != "snap" {
		return nil, snapshotref.ErrNotFound
	}
	return &workspaceapi.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: workspaceapi.SandboxSnapshotStatus{Node: "node-1", Digest: "sha256:aa", Conditions: []metav1.Condition{
			{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken},
		}},
	}, nil
}

func (r snapshotReader) SandboxAnnotations(_ context.Context, namespace, name string) (map[string]string, error) {
	if r.err != nil {
		return nil, r.err
	}
	switch namespace + "/" + name {
	case "team-a/bot":
		return map[string]string{}, nil
	case "team-a/restored":
		return map[string]string{workspaceapi.AnnotationFromSnapshot: "snap"}, nil
	}
	return nil, snapshotref.ErrNotFound
}

func noSnapshots() snapshotref.Checker { return snapshotref.NewChecker(snapshotReader{}) }

func rawRequest(t *testing.T, operation admissionv1.Operation, namespace string, obj any) admission.Request {
	t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID: "uid-3", Operation: operation, Namespace: namespace, Object: runtime.RawExtension{Raw: raw},
	}}
}

func TestSandboxHandler_RefusesASandboxFromASnapshotOfAnotherNamespace(t *testing.T) {
	handler := webhook.NewSandboxHandler(noSnapshots())
	sandbox := map[string]any{"metadata": map[string]any{"name": "copy", "annotations": map[string]string{workspaceapi.AnnotationFromSnapshot: "team-a/snap"}}}

	response := handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-b", sandbox))
	require.False(t, response.Allowed)
	assert.Contains(t, response.Result.Message, "only from a SandboxSnapshot of its own namespace")

	sandbox["metadata"].(map[string]any)["annotations"] = map[string]string{workspaceapi.AnnotationFromSnapshot: "snap"}
	response = handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-b", sandbox))
	require.False(t, response.Allowed, "team-b holds no snap")
	assert.True(t, handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-a", sandbox)).Allowed)
}

func TestSandboxHandler_KeepsTheMarkOfAnEngineInside(t *testing.T) {
	handler := webhook.NewSandboxHandler(noSnapshots())
	sandbox := func(mark ...string) map[string]any {
		annotations := map[string]string{}
		for _, value := range mark {
			annotations[workspaceapi.AnnotationEngineInside] = value
		}
		return map[string]any{"metadata": map[string]any{"name": "bot", "annotations": annotations}}
	}
	for name, c := range map[string]struct {
		old, sandbox map[string]any
		refused      string
	}{
		"a create with it":            {nil, sandbox("true"), ""},
		"a create with another value": {nil, sandbox("no"), `"no" is not "true"`},
		"given later":                 {sandbox(), sandbox("true"), ""},
		"kept":                        {sandbox("true"), sandbox("true"), ""},
		"taken off":                   {sandbox("true"), sandbox(), "it is not taken off"},
		"changed":                     {sandbox("true"), sandbox("false"), "it is not taken off"},
		"never there":                 {sandbox(), sandbox(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			request := rawRequest(t, admissionv1.Create, "team-a", c.sandbox)
			if c.old != nil {
				request.Operation = admissionv1.Update
				request.OldObject = rawRequest(t, admissionv1.Update, "team-a", c.old).Object
			}
			response := handler.Handle(t.Context(), request)
			assert.Equal(t, c.refused == "", response.Allowed)
			if c.refused != "" {
				assert.Contains(t, response.Result.Message, c.refused)
			}
		})
	}
}

func TestSandboxHandler_AnswersUnavailableWhenItCannotReadTheSnapshot(t *testing.T) {
	handler := webhook.NewSandboxHandler(snapshotref.NewChecker(snapshotReader{err: assert.AnError}))
	sandbox := map[string]any{"metadata": map[string]any{"name": "copy", "annotations": map[string]string{workspaceapi.AnnotationFromSnapshot: "snap"}}}
	response := handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-a", sandbox))
	require.False(t, response.Allowed)
	assert.Equal(t, int32(http.StatusServiceUnavailable), response.Result.Code)
}

func TestSandboxSnapshotHandler_RefusesASandboxOfAnotherNamespace(t *testing.T) {
	handler := webhook.NewSandboxSnapshotHandler(noSnapshots())
	snap := workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Spec: workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"}}

	assert.True(t, handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-a", snap)).Allowed)
	response := handler.Handle(t.Context(), rawRequest(t, admissionv1.Create, "team-b", snap))
	require.False(t, response.Allowed)
	assert.Contains(t, response.Result.Message, "Sandbox team-b/bot is not found")
	assert.True(t, handler.Handle(t.Context(), rawRequest(t, admissionv1.Update, "team-b", snap)).Allowed)
}

func TestSnapshotPinHandler_PinsAPodOfASandboxCreatedFromASnapshotToItsNode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	handler := webhook.NewSnapshotPinHandler(podcheck.NewChecker([]string{"mica-light"}), noSnapshots(), admission.NewDecoder(scheme))
	yes := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "restored", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Name: "restored", Controller: &yes,
		}}},
		Spec: corev1.PodSpec{RuntimeClassName: new("mica-light"), Containers: []corev1.Container{{Name: "main"}}},
	}

	response := handler.Handle(t.Context(), podRequest(t, admissionv1.Create, pod))
	require.True(t, response.Allowed)
	require.Len(t, response.Patches, 1)
	assert.Equal(t, "/spec/affinity", response.Patches[0].Path)
	raw, err := json.Marshal(response.Patches[0].Value)
	require.NoError(t, err)
	assert.JSONEq(t, `{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["node-1"]}]}]}}}`, string(raw))

	pod.OwnerReferences[0].Name, pod.Name = "bot", "bot"
	response = handler.Handle(t.Context(), podRequest(t, admissionv1.Create, pod))
	assert.True(t, response.Allowed)
	assert.Empty(t, response.Patches, "a Sandbox not created from a snapshot runs anywhere")

	pod.Spec.RuntimeClassName = new("runc")
	pod.OwnerReferences[0].Name = "restored"
	response = handler.Handle(t.Context(), podRequest(t, admissionv1.Create, pod))
	assert.Empty(t, response.Patches, "a Pod of another RuntimeClass is not looked at")
}

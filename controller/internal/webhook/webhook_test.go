package webhook_test

import (
	"context"
	"encoding/json"
	"errors"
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

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/controller/internal/sandboxlimit"
	"github.com/garamsh/mvmd/controller/internal/webhook"
)

func podHandler(t *testing.T) admission.Handler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	return webhook.NewPodHandler(podcheck.NewChecker([]string{"mvmd-light"}), admission.NewDecoder(scheme))
}

func podRequest(t *testing.T, operation admissionv1.Operation, pod *corev1.Pod) admission.Request {
	t.Helper()
	pod.APIVersion, pod.Kind = "v1", "Pod"
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       "uid-1",
		Operation: operation,
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

func refusedPod(runtimeClass string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "bot"},
		Spec: corev1.PodSpec{
			RuntimeClassName: new(runtimeClass),
			Containers: []corev1.Container{{
				Name:          "main",
				LivenessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}},
				EnvFrom:       []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "bot-token"}}}},
			}},
			Volumes: []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/etc"}}}},
		},
	}
}

func TestPodHandler_RefusesAnMvmdPodNamingEachField(t *testing.T) {
	for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
		response := podHandler(t).Handle(context.Background(), podRequest(t, operation, refusedPod("mvmd-light")))

		require.False(t, response.Allowed)
		assert.Equal(t, int32(http.StatusForbidden), response.Result.Code)
		assert.Equal(t,
			"spec.containers[0].livenessProbe: a Pod of an mvmd RuntimeClass carries no probe, which its VM fails while it sleeps; "+
				"spec.volumes[0].hostPath: a Pod of an mvmd RuntimeClass mounts nothing of the node's file system; "+
				"spec.containers[0].envFrom[0].secretRef: the container imports every key of a secret",
			response.Result.Message)
		assert.NotContains(t, response.Result.Message, "bot-token")
	}
}

func TestPodHandler_AnUpdateIsRefusedOnlyForWhatTheOldPodDidNotHold(t *testing.T) {
	old := refusedPod("mvmd-light")
	relabelled := old.DeepCopy()
	relabelled.Labels = map[string]string{"changed": "true"}

	response := podHandler(t).Handle(context.Background(), updateRequest(t, old, relabelled))

	assert.True(t, response.Allowed, "a Pod made before the rules is not stopped by what it already held")

	added := old.DeepCopy()
	added.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
	response = podHandler(t).Handle(context.Background(), updateRequest(t, old, added))

	require.False(t, response.Allowed, "the control: a refusal the old Pod did not hold still stands")
	assert.Equal(t, "spec.containers[0].readinessProbe: a Pod of an mvmd RuntimeClass carries no probe, which its VM fails while it sleeps", response.Result.Message)
}

func TestPodHandler_AllowsAPodOfAnotherRuntimeClass(t *testing.T) {
	response := podHandler(t).Handle(context.Background(), podRequest(t, admissionv1.Create, refusedPod("runc")))

	assert.True(t, response.Allowed)
}

func TestPodHandler_AllowsADelete(t *testing.T) {
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UID: "uid-1", Operation: admissionv1.Delete}}

	response := podHandler(t).Handle(context.Background(), request)

	assert.True(t, response.Allowed)
}

func TestPodHandler_AnswersBadRequestToAnUndecodableObject(t *testing.T) {
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       "uid-1",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte("{")},
	}}

	response := podHandler(t).Handle(context.Background(), request)

	require.False(t, response.Allowed)
	assert.Equal(t, int32(http.StatusBadRequest), response.Result.Code)
}

type fixedCounter struct {
	count int
	err   error
}

func (c fixedCounter) CountSandboxes(context.Context) (int, error) {
	return c.count, c.err
}

func sandboxRequest(operation admissionv1.Operation) admission.Request {
	raw := runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"bot","namespace":"team-a"}}`)}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UID: "uid-2", Operation: operation, Namespace: "team-a", Object: raw, OldObject: raw}}
}

func TestSandboxHandler_RefusesACreateAtTheLimitWith429MachineLimit(t *testing.T) {
	handler := webhook.NewSandboxHandler(sandboxlimit.New(2, fixedCounter{count: 2}), noSnapshots())

	response := handler.Handle(context.Background(), sandboxRequest(admissionv1.Create))

	require.False(t, response.Allowed)
	assert.Equal(t, int32(http.StatusTooManyRequests), response.Result.Code)
	assert.Equal(t, metav1.StatusReason("machine-limit"), response.Result.Reason)
	assert.Equal(t, "the cluster holds 2 Sandboxes and its limit is 2", response.Result.Message)
}

func TestSandboxHandler_AllowsACreateUnderTheLimit(t *testing.T) {
	handler := webhook.NewSandboxHandler(sandboxlimit.New(2, fixedCounter{count: 1}), noSnapshots())

	assert.True(t, handler.Handle(context.Background(), sandboxRequest(admissionv1.Create)).Allowed)
}

func TestSandboxHandler_AllowsEveryCreateWithNoLimit(t *testing.T) {
	handler := webhook.NewSandboxHandler(sandboxlimit.New(0, fixedCounter{count: 100}), noSnapshots())

	assert.True(t, handler.Handle(context.Background(), sandboxRequest(admissionv1.Create)).Allowed)
}

func TestSandboxHandler_AllowsAnUpdateOverTheLimit(t *testing.T) {
	handler := webhook.NewSandboxHandler(sandboxlimit.New(2, fixedCounter{count: 5}), noSnapshots())

	for _, operation := range []admissionv1.Operation{admissionv1.Update, admissionv1.Delete} {
		assert.True(t, handler.Handle(context.Background(), sandboxRequest(operation)).Allowed, operation)
	}
}

func TestSandboxHandler_AnswersInternalErrorWhenItCannotCount(t *testing.T) {
	handler := webhook.NewSandboxHandler(sandboxlimit.New(2, fixedCounter{err: errors.New("the API server is unreachable")}), noSnapshots())

	response := handler.Handle(context.Background(), sandboxRequest(admissionv1.Create))

	require.False(t, response.Allowed)
	assert.Equal(t, int32(http.StatusInternalServerError), response.Result.Code)
}

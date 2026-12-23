//go:build envtest_real

package tests_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// A Suspended Sandbox's limits are changed and it is set Running in one patch
// after the Sandbox controller's Pod was made with the pin: mica-controller,
// wired as the binary wires it, takes the pin and the annotation off and
// deletes the Pending Pod. No Node object exists, as for a node that is gone.
func TestWebhooks_AChangedSandboxAndItsPendingPodLoseTheSuspendPin(t *testing.T) {
	c := startCluster(t, "")
	ctx := t.Context()
	key := client.ObjectKey{Namespace: "team-a", Name: "bot"}

	spec := corev1.PodSpec{Containers: []corev1.Container{{
		Name: "main", Image: "registry.example/ws:1",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
	}}}
	digest, err := suspendpin.TemplateDigest(spec)
	require.NoError(t, err)
	pin := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: suspendpin.PinTerms(nil, "gone")}}}
	box := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Annotations: map[string]string{
		workspaceapi.AnnotationSuspendSnapshot: workspaceapi.SuspendSnapshot{Node: "gone", Handler: "mica-light", SnapshotID: "suspend-1", Digest: "sha256:abc", TemplateDigest: digest}.String(),
	}}}
	box.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	box.Spec.PodTemplate.Spec = *spec.DeepCopy()
	box.Spec.PodTemplate.Spec.Affinity = pin
	require.NoError(t, c.Create(ctx, box))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, OwnerReferences: []metav1.OwnerReference{
			{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: box.Name, UID: box.UID, Controller: new(true)},
		}},
		Spec: *box.Spec.PodTemplate.Spec.DeepCopy(),
	}
	require.NoError(t, c.Create(ctx, pod))

	// The control: unchanged, the Sandbox and its Pod keep the pin.
	require.Never(t, func() bool {
		got := &sandboxv1beta1.Sandbox{}
		return c.Get(ctx, key, got) != nil || got.Annotations[workspaceapi.AnnotationSuspendSnapshot] == "" || c.Get(ctx, key, &corev1.Pod{}) != nil
	}, 2*time.Second, 100*time.Millisecond)

	require.NoError(t, c.Get(ctx, key, box))
	patch := client.MergeFrom(box.DeepCopy())
	box.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	box.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeRunning
	require.NoError(t, c.Patch(ctx, box, patch))

	require.EventuallyWithT(t, func(tc *assert.CollectT) {
		got := &sandboxv1beta1.Sandbox{}
		require.NoError(tc, c.Get(ctx, key, got))
		assert.NotContains(tc, got.Annotations, workspaceapi.AnnotationSuspendSnapshot)
		assert.Contains(tc, got.Annotations, workspaceapi.AnnotationSuspendReleased)
		assert.Empty(tc, suspendpin.RequiredTerms(got.Spec.PodTemplate.Spec.Affinity))
		assert.True(tc, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Pod{})), "the Pending Pod is deleted")
	}, 20*time.Second, 100*time.Millisecond)
}

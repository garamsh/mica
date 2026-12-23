//go:build envtest_real

package tests_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/garamsh/mica/controller/internal/suspendrelease"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// sandboxPodLabel is the label agent-sandbox's controller puts on a Sandbox's
// Pod, which mica-controller selects the Pods it caches by.
const sandboxPodLabel = "agents.x-k8s.io/sandbox-name-hash"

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
	// The Sandbox's own requirement on a node's name, which the pin replaced.
	own := []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"forbidden"}}}}}
	replaced, err := suspendpin.Replaced(own)
	require.NoError(t, err)
	pin := affinityOf(suspendpin.PinTerms(own, "gone"))
	box := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Annotations: map[string]string{
		workspaceapi.AnnotationSuspendSnapshot: workspaceapi.SuspendSnapshot{Node: "gone", Handler: "mica-light", SnapshotID: "suspend-1", Digest: "sha256:abc", TemplateDigest: digest, TermsBeforePin: replaced}.String(),
	}}}
	box.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	box.Spec.PodTemplate.Spec = *spec.DeepCopy()
	box.Spec.PodTemplate.Spec.Affinity = pin
	require.NoError(t, c.Create(ctx, box))

	pod := &corev1.Pod{
		ObjectMeta: sandboxPodMeta(box),
		Spec:       *box.Spec.PodTemplate.Spec.DeepCopy(),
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
		assert.Equal(tc, own, suspendpin.RequiredTerms(got.Spec.PodTemplate.Spec.Affinity))
		assert.True(tc, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Pod{})), "the Pending Pod is deleted")
	}, 20*time.Second, 100*time.Millisecond)

	// The next Pod, made from the podTemplate as the Sandbox controller makes
	// it, keeps the Sandbox off the node it forbids.
	require.NoError(t, c.Get(ctx, key, box))
	require.NoError(t, c.Create(ctx, &corev1.Pod{ObjectMeta: sandboxPodMeta(box), Spec: *box.Spec.PodTemplate.Spec.DeepCopy()}))
	next := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, key, next))
	assert.Equal(t, own, suspendpin.RequiredTerms(next.Spec.Affinity))
}

// A typed client writes a Sandbox back without the empty lists its creator
// gave it. Resuming it so changes nothing the digest covers, so it stays
// pinned and keeps the annotation that restores it.
func TestWebhooks_ATypedUpdateThatOnlyResumesKeepsThePin(t *testing.T) {
	c := startCluster(t, "")
	ctx := t.Context()
	key := client.ObjectKey{Namespace: "team-a", Name: "bot"}

	// The node agent digests the podTemplate as the API server answers it.
	raw := map[string]any{"containers": []any{map[string]any{"name": "main", "image": "registry.example/ws:1", "args": []any{}, "env": []any{}}}}
	var spec corev1.PodSpec
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &spec))
	require.NotNil(t, spec.Containers[0].Args, "the setup: the empty list is read as one")
	digest, err := suspendpin.TemplateDigest(spec)
	require.NoError(t, err)

	created := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxv1beta1.GroupVersion.String(), "kind": "Sandbox",
		"metadata": map[string]any{"namespace": key.Namespace, "name": key.Name, "annotations": map[string]any{
			workspaceapi.AnnotationSuspendSnapshot: workspaceapi.SuspendSnapshot{Node: "gone", Handler: "mica-light", SnapshotID: "suspend-1", Digest: "sha256:abc", TemplateDigest: digest}.String(),
		}},
		"spec": map[string]any{"operatingMode": "Suspended", "podTemplate": map[string]any{"spec": raw}},
	}}
	require.NoError(t, c.Create(ctx, created))
	held, found, err := unstructured.NestedSlice(created.Object, "spec", "podTemplate", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)
	require.Contains(t, held[0], "args", "the setup: the API server keeps the empty list")

	box := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(ctx, key, box))
	box.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeRunning
	require.NoError(t, c.Update(ctx, box))

	require.Never(t, func() bool {
		got := &sandboxv1beta1.Sandbox{}
		return c.Get(ctx, key, got) != nil || got.Annotations[workspaceapi.AnnotationSuspendSnapshot] == ""
	}, 3*time.Second, 100*time.Millisecond)
}

// boundAfterRead schedules each Pod it answers before its caller acts on what
// was read.
type boundAfterRead struct {
	client.Client
}

func (b boundAfterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := b.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	return b.SubResource("binding").Create(ctx, pod.DeepCopy(), &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "gone"}})
}

// A Pod scheduled between the read and the delete keeps running: the delete
// names the version that was read.
func TestWebhooks_APodBoundSinceItWasReadIsNotDeleted(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{agentSandboxCRDs(t)}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sandboxv1beta1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()
	key := client.ObjectKey{Namespace: "default", Name: "bot"}

	box := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Annotations: map[string]string{
		workspaceapi.AnnotationSuspendReleased: workspaceapi.SuspendReleased{Node: "gone", SnapshotID: "suspend-1"}.String(),
	}}}
	box.Spec.PodTemplate.Spec = corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "registry.example/ws:1"}}}
	require.NoError(t, c.Create(ctx, box))
	pod := &corev1.Pod{ObjectMeta: sandboxPodMeta(box), Spec: *box.Spec.PodTemplate.Spec.DeepCopy()}
	pod.Spec.Affinity = affinityOf(suspendpin.PinTerms(nil, "gone"))
	require.NoError(t, c.Create(ctx, pod))

	r := &suspendrelease.Reconciler{Client: c, Pods: boundAfterRead{c}, Events: events.NewFakeRecorder(1)}
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})

	assert.True(t, apierrors.IsConflict(err), "the delete is refused: %v", err)
	got := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, key, got))
	assert.Equal(t, "gone", got.Spec.NodeName)
	assert.Nil(t, got.DeletionTimestamp)
}

func affinityOf(terms []corev1.NodeSelectorTerm) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}
}

// sandboxPodMeta is the metadata of box's Pod as the Sandbox controller makes
// it.
func sandboxPodMeta(box *sandboxv1beta1.Sandbox) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name, Labels: map[string]string{sandboxPodLabel: "hash"}, OwnerReferences: []metav1.OwnerReference{
		{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: box.Name, UID: box.UID, Controller: new(true)},
	}}
}

// mica-controller's ServiceAccount, granted what the chart grants it, deletes
// no Pod that is scheduled or that no Sandbox controls; who else may delete
// Pods is left to RBAC.
func TestChart_MicaControllerDeletesOnlyASandboxsUnscheduledPod(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	objs := render(t)
	for _, o := range objs {
		switch {
		case o.GetName() == "mica-controller" && (o.GetKind() == "ClusterRole" || o.GetKind() == "ClusterRoleBinding"),
			o.GetKind() == "ValidatingAdmissionPolicy", o.GetKind() == "ValidatingAdmissionPolicyBinding":
			require.NoError(t, admin.Create(ctx, o.DeepCopy()), "create %s %s", o.GetKind(), o.GetName())
		}
	}
	require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "someone"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "mica-controller"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "someone"}},
	}))
	as := func(name string) client.Client {
		u, err := env.AddUser(envtest.User{Name: name}, cfg)
		require.NoError(t, err)
		c, err := client.New(u.Config(), client.Options{Scheme: scheme})
		require.NoError(t, err)
		return c
	}
	controller := as("system:serviceaccount:" + releaseNamespace + ":mica-controller")
	someone := as("someone")

	owner := []metav1.OwnerReference{{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: "bot", UID: "sb-uid", Controller: new(true)}}
	pod := func(name, node string, owners []metav1.OwnerReference) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, OwnerReferences: owners},
			Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "main", Image: "registry.example/ws:1"}}},
		}
		require.NoError(t, admin.Create(ctx, p))
		return p
	}
	// A dry run, which admission judges, so the same Pod is asked about until
	// the policy is in force.
	scheduled := pod("scheduled", "node-a", owner)
	require.Eventually(t, func() bool {
		return apierrors.IsInvalid(controller.Delete(ctx, scheduled.DeepCopy(), client.DryRunAll))
	}, 30*time.Second, 200*time.Millisecond, "a scheduled Pod's delete is refused")

	for name, p := range map[string]*corev1.Pod{
		"owned by nothing":     pod("lone", "", nil),
		"owned by a Job":       pod("job", "", []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "j", UID: "job-uid", Controller: new(true)}}),
		"not its controller's": pod("kept", "", []metav1.OwnerReference{{APIVersion: owner[0].APIVersion, Kind: "Sandbox", Name: "bot", UID: "sb-uid"}}),
	} {
		assert.True(t, apierrors.IsInvalid(controller.Delete(ctx, p, client.DryRunAll)), name)
	}
	assert.NoError(t, controller.Delete(ctx, pod("pending", "", owner)), "the Pod the controller deletes")
	assert.NoError(t, someone.Delete(ctx, scheduled.DeepCopy(), client.DryRunAll), "another account")
	assert.NoError(t, admin.Delete(ctx, scheduled, client.DryRunAll), "an admin")
}

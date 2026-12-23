package suspendrelease_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/garamsh/mica/controller/internal/suspendrelease"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

var (
	key  = client.ObjectKey{Namespace: "team-a", Name: "bot"}
	zone = corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}
)

func affinity(terms []corev1.NodeSelectorTerm) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}
}

// suspended is a Sandbox a node agent suspended on node-a: its annotation
// names the snapshot and the digest of the podTemplate, and its podTemplate
// is pinned to the node. No Node object exists: the controller needs none, so
// a node that is down or gone changes nothing it does.
func suspended(t *testing.T) *sandboxv1beta1.Sandbox {
	t.Helper()
	box := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "sb-uid", Annotations: map[string]string{}}}
	box.Spec.PodTemplate.Spec = corev1.PodSpec{Containers: []corev1.Container{{
		Name: "main", Image: "img:1",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
	}}}
	digest, err := suspendpin.TemplateDigest(box.Spec.PodTemplate.Spec)
	require.NoError(t, err)
	box.Annotations[workspaceapi.AnnotationSuspendSnapshot] = workspaceapi.SuspendSnapshot{Node: "node-a", Handler: "mica", SnapshotID: "suspend-1", Digest: "sha256:abc", TemplateDigest: digest}.String()
	box.Spec.PodTemplate.Spec.Affinity = affinity(suspendpin.PinTerms([]corev1.NodeSelectorTerm{zone}, "node-a"))
	return box
}

func enlarge(box *sandboxv1beta1.Sandbox) {
	box.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
}

// podOf is the Pod the Sandbox controller makes of box, not scheduled.
func podOf(box *sandboxv1beta1.Sandbox) *corev1.Pod {
	spec := box.Spec.PodTemplate.Spec.DeepCopy()
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: box.Namespace, Name: box.Name, UID: "pod-uid",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: box.Name, UID: box.UID, Controller: new(true)}},
		},
		Spec: *spec,
	}
}

type fixture struct {
	c        client.Client
	r        *suspendrelease.Reconciler
	recorder *events.FakeRecorder
}

func newFixture(t *testing.T, objects ...client.Object) fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, sandboxv1beta1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	recorder := events.NewFakeRecorder(10)
	return fixture{c: c, r: &suspendrelease.Reconciler{Client: c, Pods: c, Events: recorder}, recorder: recorder}
}

func (f fixture) reconcile(t *testing.T) {
	t.Helper()
	_, err := f.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
}

func (f fixture) sandbox(t *testing.T) *sandboxv1beta1.Sandbox {
	t.Helper()
	box := &sandboxv1beta1.Sandbox{}
	require.NoError(t, f.c.Get(t.Context(), key, box))
	return box
}

func (f fixture) podHeld(t *testing.T) bool {
	t.Helper()
	err := f.c.Get(t.Context(), key, &corev1.Pod{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func assertReleased(t *testing.T, box *sandboxv1beta1.Sandbox) {
	t.Helper()
	assert.NotContains(t, box.Annotations, workspaceapi.AnnotationSuspendSnapshot)
	assert.JSONEq(t, `{"node":"node-a","snapshotId":"suspend-1"}`, box.Annotations[workspaceapi.AnnotationSuspendReleased])
	assert.Equal(t, []corev1.NodeSelectorTerm{zone}, suspendpin.RequiredTerms(box.Spec.PodTemplate.Spec.Affinity), "the pin is gone and the Sandbox's own term stays")
}

func assertKept(t *testing.T, was, box *sandboxv1beta1.Sandbox) {
	t.Helper()
	assert.Equal(t, was.Annotations, box.Annotations)
	assert.Equal(t, was.Spec.PodTemplate.Spec.Affinity, box.Spec.PodTemplate.Spec.Affinity)
}

// The podTemplate changed while the Sandbox is Suspended: it loses the pin and
// the annotation before any Pod of it exists.
func TestAChangedSuspendedSandboxLosesItsPin(t *testing.T) {
	box := suspended(t)
	box.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	enlarge(box)
	f := newFixture(t, box)

	f.reconcile(t)

	assertReleased(t, f.sandbox(t))
	require.Len(t, f.recorder.Events, 1)
	assert.Contains(t, <-f.recorder.Events, suspendrelease.ReasonDiscarded)
}

// The template changed and Running set in one patch: the Sandbox controller
// made the Pod with the pin before this one acted. The Pod is Pending and not
// scheduled, so it is deleted to be made again without the pin.
func TestAPendingPodMadeWithThePinIsDeleted(t *testing.T) {
	box := suspended(t)
	enlarge(box)
	f := newFixture(t, box, podOf(box))

	f.reconcile(t)
	assertReleased(t, f.sandbox(t))
	f.reconcile(t) // as the release's own update has it

	assert.False(t, f.podHeld(t))
}

func TestAnUnchangedSandboxStaysPinned(t *testing.T) {
	for name, change := range map[string]func(*sandboxv1beta1.Sandbox){
		"unchanged": func(*sandboxv1beta1.Sandbox) {},
		"a limit written another way": func(b *sandboxv1beta1.Sandbox) {
			b.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1024Mi")
		},
		"changed, its annotation without a digest": func(b *sandboxv1beta1.Sandbox) {
			b.Annotations[workspaceapi.AnnotationSuspendSnapshot] = workspaceapi.SuspendSnapshot{Node: "node-a", Handler: "mica", SnapshotID: "suspend-1", Digest: "sha256:abc"}.String()
			enlarge(b)
		},
		"changed, its digest of another release": func(b *sandboxv1beta1.Sandbox) {
			b.Annotations[workspaceapi.AnnotationSuspendSnapshot] = workspaceapi.SuspendSnapshot{Node: "node-a", Handler: "mica", SnapshotID: "suspend-1", Digest: "sha256:abc", TemplateDigest: "v0:abc"}.String()
			enlarge(b)
		},
	} {
		t.Run(name, func(t *testing.T) {
			box := suspended(t)
			change(box)
			was := box.DeepCopy()
			f := newFixture(t, box, podOf(box))

			f.reconcile(t)

			assertKept(t, was, f.sandbox(t))
			assert.True(t, f.podHeld(t))
			assert.Empty(t, f.recorder.Events)
		})
	}
}

// A scheduled Pod's node decides what to restore: neither the Pod nor the
// Sandbox is touched, Pending or Running.
func TestAChangedSandboxWithAScheduledPodIsLeft(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodPending, corev1.PodRunning} {
		t.Run(string(phase), func(t *testing.T) {
			box := suspended(t)
			enlarge(box)
			was := box.DeepCopy()
			pod := podOf(box)
			pod.Spec.NodeName, pod.Status.Phase = "node-a", phase
			f := newFixture(t, box, pod)

			f.reconcile(t)

			assertKept(t, was, f.sandbox(t))
			assert.True(t, f.podHeld(t))
		})
	}
}

// Of a released Sandbox's Pods, only one not scheduled that still requires the
// pin's node is deleted.
func TestOfAReleasedSandboxsPodsOnlyAPendingPinnedOneIsDeleted(t *testing.T) {
	released := func(t *testing.T) *sandboxv1beta1.Sandbox {
		box := suspended(t)
		delete(box.Annotations, workspaceapi.AnnotationSuspendSnapshot)
		box.Annotations[workspaceapi.AnnotationSuspendReleased] = workspaceapi.SuspendReleased{Node: "node-a", SnapshotID: "suspend-1"}.String()
		return box
	}
	for name, tc := range map[string]struct {
		pod  func(*sandboxv1beta1.Sandbox, *corev1.Pod)
		held bool
	}{
		"pending with the pin": {pod: func(*sandboxv1beta1.Sandbox, *corev1.Pod) {}},
		"scheduled":            {pod: func(_ *sandboxv1beta1.Sandbox, p *corev1.Pod) { p.Spec.NodeName = "node-a" }, held: true},
		"made without the pin": {pod: func(_ *sandboxv1beta1.Sandbox, p *corev1.Pod) { p.Spec.Affinity = nil }, held: true},
		"not the Sandbox's":    {pod: func(_ *sandboxv1beta1.Sandbox, p *corev1.Pod) { p.OwnerReferences = nil }, held: true},
		"the template pinned again": {pod: func(b *sandboxv1beta1.Sandbox, _ *corev1.Pod) {
			b.Spec.PodTemplate.Spec.Affinity = affinity(suspendpin.PinTerms(nil, "node-a"))
		}, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			box := released(t)
			pod := podOf(box)
			box.Spec.PodTemplate.Spec.Affinity = affinity([]corev1.NodeSelectorTerm{zone})
			tc.pod(box, pod)
			f := newFixture(t, box, pod)

			f.reconcile(t)

			assert.Equal(t, tc.held, f.podHeld(t))
		})
	}
}

// A release puts back what the pin replaced, from the annotation it takes off.
func TestAReleasePutsBackTheNodeNameRequirementThePinReplaced(t *testing.T) {
	box := suspended(t)
	own := []corev1.NodeSelectorTerm{*zone.DeepCopy()}
	own[0].MatchFields = []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"node-b"}}}
	named, err := workspaceapi.ParseSuspendSnapshot(box.Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	named.TermsBeforePin, err = suspendpin.Replaced(own)
	require.NoError(t, err)
	box.Annotations[workspaceapi.AnnotationSuspendSnapshot] = named.String()
	box.Spec.PodTemplate.Spec.Affinity = affinity(suspendpin.PinTerms(own, "node-a"))
	enlarge(box)
	f := newFixture(t, box)

	f.reconcile(t)

	assert.Equal(t, own, suspendpin.RequiredTerms(f.sandbox(t).Spec.PodTemplate.Spec.Affinity))
}

// A Sandbox changed between the controller's read and its patch is read again
// rather than written over: the patch names the version that was read.
func TestASandboxChangedSinceItWasReadIsNotPatched(t *testing.T) {
	box := suspended(t)
	enlarge(box)
	f := newFixture(t, box)
	f.r.Client = changedAfterRead{f.c.(client.WithWatch)}

	_, err := f.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})

	assert.True(t, apierrors.IsConflict(err), "the patch is refused: %v", err)
	got := f.sandbox(t)
	assert.Contains(t, got.Annotations, workspaceapi.AnnotationSuspendSnapshot)
	assert.NotContains(t, got.Annotations, workspaceapi.AnnotationSuspendReleased)
	assert.Empty(t, f.recorder.Events)
}

// changedAfterRead changes each Sandbox it answers before its caller acts on
// what was read.
type changedAfterRead struct{ client.WithWatch }

func (c changedAfterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.WithWatch.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	box, ok := obj.(*sandboxv1beta1.Sandbox)
	if !ok {
		return nil
	}
	other := box.DeepCopy()
	other.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeRunning
	return c.Update(ctx, other)
}

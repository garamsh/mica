package cluster

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/garamsh/mica/lib/workspaceapi"
)

func sandbox(name, mode string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agents.x-k8s.io/v1beta1",
		"kind":       "Sandbox",
		"metadata":   map[string]any{"name": name, "namespace": "ws"},
		"spec":       map[string]any{"operatingMode": mode},
	}}
}

func podOf(name, sandbox, node, class string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ws", UID: types.UID("uid-" + name), OwnerReferences: []metav1.OwnerReference{{APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Name: sandbox}}},
		Spec:       corev1.PodSpec{NodeName: node, RuntimeClassName: &class},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// world is a world of one node, n1, holding the Sandbox "a" running in a MICA
// RuntimeClass, and the Sandboxes no suspend-node may touch: "own", which its
// user suspended, "runc", whose Pod is of another RuntimeClass, and "far",
// which runs on another node.
func world(t *testing.T, cordoned bool) (*fake.Clientset, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	cs := fake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{Unschedulable: cordoned}},
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "mica-light", Labels: map[string]string{labelPartOf: "micad"}}},
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "runc"}},
		podOf("a-pod", "a", "n1", "mica-light"),
		podOf("own-pod", "own", "n1", "mica-light"),
		podOf("runc-pod", "runc", "n1", "runc"),
		podOf("far-pod", "far", "n2", "mica-light"),
	)
	// The fake would guess the resource of kind Sandbox as "sandboxs", so the
	// Sandboxes are made through the client rather than given to it.
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList", sandboxResource: "SandboxList", snapshotResource: "SandboxSnapshotList"})
	for _, sb := range []*unstructured.Unstructured{sandbox("a", "Running"), sandbox("own", "Suspended"), sandbox("runc", "Running"), sandbox("far", "Running")} {
		_, err := dyn.Resource(sandboxResource).Namespace("ws").Create(context.Background(), sb, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	return cs, dyn
}

func getSandbox(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) *unstructured.Unstructured {
	t.Helper()
	sb, err := dyn.Resource(sandboxResource).Namespace("ws").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return sb
}

func modeOf(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) string {
	t.Helper()
	m, _, _ := unstructured.NestedString(getSandbox(t, dyn, name).Object, "spec", "operatingMode")
	return m
}

// keepVM plays agent-sandbox and the node agent for a Sandbox made Suspended:
// its Pod is deleted and its snapshot named on it.
func keepVM(t *testing.T, cs *fake.Clientset, dyn *dynamicfake.FakeDynamicClient, name string) {
	ctx := context.Background()
	for range 500 {
		if modeOf(t, dyn, name) == workspaceapi.OperatingModeSuspended {
			assert.NoError(t, cs.CoreV1().Pods("ws").Delete(ctx, name+"-pod", metav1.DeleteOptions{}))
			sb := getSandbox(t, dyn, name)
			ann := sb.GetAnnotations()
			ann[workspaceapi.AnnotationSuspendSnapshot] = `{"node":"n1"}`
			sb.SetAnnotations(ann)
			_, err := dyn.Resource(sandboxResource).Namespace("ws").Update(ctx, sb, metav1.UpdateOptions{})
			assert.NoError(t, err)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("Sandbox %s was never made Suspended", name)
}

// runPod plays agent-sandbox and the kubelet for a Sandbox made Running: its
// next Pod is made, in the phase given.
func runPod(t *testing.T, cs *fake.Clientset, dyn *dynamicfake.FakeDynamicClient, name string, phase corev1.PodPhase) {
	for range 500 {
		if modeOf(t, dyn, name) == operatingModeRunning {
			p := podOf(name+"-next", name, "n1", "mica-light")
			p.Status.Phase = phase
			_, err := cs.CoreV1().Pods("ws").Create(context.Background(), p, metav1.CreateOptions{})
			assert.NoError(t, err)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("Sandbox %s was never made Running", name)
}

func TestSuspendNode_SuspendsTheNodesRunningSandboxesAndResumeNodeUndoesOnlyThat(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	var out bytes.Buffer
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { defer close(done); keepVM(t, cs, dyn, "a") }()

	require.NoError(t, s.SuspendNode(ctx, "n1", 5*time.Second), out.String())
	<-done
	n, err := cs.CoreV1().Nodes().Get(ctx, "n1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, n.Spec.Unschedulable, "the node is cordoned")
	assert.Equal(t, "true", n.Annotations[AnnotationCordonedForReboot])
	assert.Equal(t, workspaceapi.OperatingModeSuspended, modeOf(t, dyn, "a"))
	assert.Equal(t, "n1", getSandbox(t, dyn, "a").GetAnnotations()[AnnotationSuspendedForNode])
	for _, untouched := range []string{"own", "runc", "far"} {
		assert.NotContains(t, getSandbox(t, dyn, untouched).GetAnnotations(), AnnotationSuspendedForNode, untouched)
	}
	assert.Equal(t, "Running", modeOf(t, dyn, "runc"), "a Pod of another RuntimeClass is not micad's")
	assert.Equal(t, "Running", modeOf(t, dyn, "far"), "a Sandbox of another node is not suspended")

	done = make(chan struct{})
	go func() { defer close(done); runPod(t, cs, dyn, "a", corev1.PodRunning) }()
	require.NoError(t, s.ResumeNode(ctx, "n1", 5*time.Second))
	<-done
	assert.Equal(t, "Running", modeOf(t, dyn, "a"))
	assert.NotContains(t, getSandbox(t, dyn, "a").GetAnnotations(), AnnotationSuspendedForNode)
	assert.Equal(t, workspaceapi.OperatingModeSuspended, modeOf(t, dyn, "own"), "a Sandbox its user suspended stays Suspended")
	n, err = cs.CoreV1().Nodes().Get(ctx, "n1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, n.Spec.Unschedulable, "the node suspend-node cordoned is uncordoned")
	assert.NotContains(t, n.Annotations, AnnotationCordonedForReboot)
}

func TestResumeNode_LeavesCordonedANodeSuspendNodeDidNotCordon(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, true)
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &bytes.Buffer{}, Poll: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { defer close(done); keepVM(t, cs, dyn, "a") }()
	require.NoError(t, s.SuspendNode(ctx, "n1", 5*time.Second))
	<-done
	done = make(chan struct{})
	go func() { defer close(done); runPod(t, cs, dyn, "a", corev1.PodRunning) }()
	require.NoError(t, s.ResumeNode(ctx, "n1", 5*time.Second))
	<-done

	n, err := cs.CoreV1().Nodes().Get(ctx, "n1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, n.Spec.Unschedulable, "the operator's own cordon stays")
	assert.Equal(t, "Running", modeOf(t, dyn, "a"), "the control: its Sandbox is resumed all the same")
}

func TestSuspendNode_ReportsASandboxWhoseVMWasNotKept(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	_, err := cs.CoreV1().Events("ws").Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "a-later", Namespace: "ws"},
		InvolvedObject: corev1.ObjectReference{Kind: "Sandbox", Name: "a", Namespace: "ws"},
		Reason:         reasonSuspendSnapshotFailed, Message: "snapshot: disk full", LastTimestamp: metav1.NewTime(time.Unix(200, 0)),
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.CoreV1().Events("ws").Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "b-earlier", Namespace: "ws"},
		InvolvedObject: corev1.ObjectReference{Kind: "Sandbox", Name: "a", Namespace: "ws"},
		Reason:         reasonSuspendSnapshotFailed, Message: "an earlier failure", LastTimestamp: metav1.NewTime(time.Unix(100, 0)),
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &bytes.Buffer{}, Poll: 5 * time.Millisecond}

	err = s.SuspendNode(ctx, "n1", 50*time.Millisecond)
	require.Error(t, err, "a Pod that never ended and a snapshot never named fail the command")
	assert.Contains(t, err.Error(), "Sandbox ws/a was not suspended within 50ms: SuspendSnapshotFailed: snapshot: disk full", "the last failure is the one reported")
}

// A suspend-node run again after one that timed out waits for the Sandbox it
// already set Suspended, rather than finding nothing running and passing.
func TestSuspendNode_RunAgainWaitsForTheSandboxesAnEarlierRunSuspended(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	var out bytes.Buffer
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: 5 * time.Millisecond}
	require.ErrorContains(t, s.SuspendNode(ctx, "n1", 30*time.Millisecond), "Sandbox ws/a was not suspended", "the first run times out: nothing keeps the VM")
	require.Equal(t, workspaceapi.OperatingModeSuspended, modeOf(t, dyn, "a"))

	out.Reset()
	require.ErrorContains(t, s.SuspendNode(ctx, "n1", 30*time.Millisecond), "Sandbox ws/a was not suspended", "a run again with the VM still not kept fails again")
	assert.Contains(t, out.String(), "node n1 is cordoned by an earlier suspend-node; resume-node uncordons it")

	sb := getSandbox(t, dyn, "a")
	sb.SetAnnotations(map[string]string{AnnotationSuspendedForNode: "n1", workspaceapi.AnnotationSuspendSnapshot: `{"node":"n1"}`})
	_, err := dyn.Resource(sandboxResource).Namespace("ws").Update(ctx, sb, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, s.SuspendNode(ctx, "n1", 30*time.Millisecond), "Sandbox ws/a was not suspended", "a snapshot named while the Pod still runs is not yet kept")
	require.NoError(t, cs.CoreV1().Pods("ws").Delete(ctx, "a-pod", metav1.DeleteOptions{}))
	require.NoError(t, s.SuspendNode(ctx, "n1", 5*time.Second), "the control: a run again succeeds once the Pod is gone and the VM kept")
}

// A run again after a timeout succeeds once the node agent keeps the VM.
func TestSuspendNode_RunAgainSucceedsOnceTheVMIsKept(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &bytes.Buffer{}, Poll: 5 * time.Millisecond}
	require.Error(t, s.SuspendNode(ctx, "n1", 30*time.Millisecond))

	done := make(chan struct{})
	go func() { defer close(done); keepVM(t, cs, dyn, "a") }()
	require.NoError(t, s.SuspendNode(ctx, "n1", 5*time.Second), "the control: a run again succeeds once the VM is kept")
	<-done
	assert.NotContains(t, getSandbox(t, dyn, "own").GetAnnotations(), AnnotationSuspendedForNode, "a Sandbox its user suspended is still not taken")
}

// A Sandbox whose Pod ended without its snapshot, as after SuspendSnapshotFailed,
// is reported by every run again, not passed for having no Pod left.
func TestSuspendNode_RunAgainReportsASandboxWhoseSnapshotFailed(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &bytes.Buffer{}, Poll: 5 * time.Millisecond}
	require.Error(t, s.SuspendNode(ctx, "n1", 30*time.Millisecond))
	require.NoError(t, cs.CoreV1().Pods("ws").Delete(ctx, "a-pod", metav1.DeleteOptions{}))
	_, err := cs.CoreV1().Events("ws").Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e", Namespace: "ws"},
		InvolvedObject: corev1.ObjectReference{Kind: "Sandbox", Name: "a", Namespace: "ws"},
		Reason:         reasonSuspendSnapshotFailed, Message: "snapshot: disk full", LastTimestamp: metav1.NewTime(time.Unix(200, 0)),
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	err = s.SuspendNode(ctx, "n1", 30*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Sandbox ws/a was not suspended within 30ms: SuspendSnapshotFailed: snapshot: disk full")
}

// A Sandbox whose Pod the node agent refuses fails resume-node with the
// kubelet's last event of that Pod, and is waited for by a run again, which
// succeeds once the Pod runs.
func TestResumeNode_ReportsASandboxWhosePodDoesNotRun(t *testing.T) {
	ctx := context.Background()
	cs, dyn := world(t, false)
	var out bytes.Buffer
	s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { defer close(done); keepVM(t, cs, dyn, "a") }()
	require.NoError(t, s.SuspendNode(ctx, "n1", 5*time.Second))
	<-done

	require.ErrorContains(t, s.ResumeNode(ctx, "n1", 30*time.Millisecond), "Sandbox ws/a does not run 30ms after it was resumed: it has no Pod")

	runPod(t, cs, dyn, "a", corev1.PodPending)
	for name, e := range map[string]corev1.Event{
		"earlier":   {InvolvedObject: corev1.ObjectReference{UID: "uid-a-next"}, Type: corev1.EventTypeWarning, Message: "an earlier failure", LastTimestamp: metav1.NewTime(time.Unix(100, 0))},
		"last":      {InvolvedObject: corev1.ObjectReference{UID: "uid-a-next"}, Type: corev1.EventTypeWarning, Message: "restore refused", LastTimestamp: metav1.NewTime(time.Unix(200, 0))},
		"normal":    {InvolvedObject: corev1.ObjectReference{UID: "uid-a-next"}, Type: corev1.EventTypeNormal, Message: "pulled", LastTimestamp: metav1.NewTime(time.Unix(300, 0))},
		"other-pod": {InvolvedObject: corev1.ObjectReference{UID: "uid-before"}, Type: corev1.EventTypeWarning, Message: "of the Pod before", LastTimestamp: metav1.NewTime(time.Unix(400, 0))},
	} {
		e.ObjectMeta = metav1.ObjectMeta{Name: name, Namespace: "ws"}
		e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason = "Pod", "a-next", "FailedCreatePodSandBox"
		_, err := cs.CoreV1().Events("ws").Create(ctx, &e, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	require.ErrorContains(t, s.ResumeNode(ctx, "n1", 30*time.Millisecond), "Sandbox ws/a does not run 30ms after it was resumed: its Pod a-next is Pending: FailedCreatePodSandBox: restore refused")
	assert.Equal(t, "n1", getSandbox(t, dyn, "a").GetAnnotations()[AnnotationSuspendedForNode], "it stays marked, so a run again waits for it")

	p, err := cs.CoreV1().Pods("ws").Get(ctx, "a-next", metav1.GetOptions{})
	require.NoError(t, err)
	p.Status.Phase = corev1.PodRunning
	_, err = cs.CoreV1().Pods("ws").UpdateStatus(ctx, p, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, s.ResumeNode(ctx, "n1", 5*time.Second), "control: a run again succeeds once the Pod runs")
	assert.NotContains(t, getSandbox(t, dyn, "a").GetAnnotations(), AnnotationSuspendedForNode)
}

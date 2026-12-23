package snapshotref_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/controller/internal/snapshotref"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeReader holds SandboxSnapshots and Sandboxes' annotations by namespace/name.
type fakeReader struct {
	snapshots map[string]*workspaceapi.SandboxSnapshot
	sandboxes map[string]map[string]string
	err       error
}

func (f fakeReader) SandboxSnapshot(_ context.Context, namespace, name string) (*workspaceapi.SandboxSnapshot, error) {
	if f.err != nil {
		return nil, f.err
	}
	s, ok := f.snapshots[namespace+"/"+name]
	if !ok {
		return nil, snapshotref.ErrNotFound
	}
	return s.DeepCopy(), nil
}

func (f fakeReader) SandboxAnnotations(_ context.Context, namespace, name string) (map[string]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	a, ok := f.sandboxes[namespace+"/"+name]
	if !ok {
		return nil, snapshotref.ErrNotFound
	}
	return a, nil
}

func readySnapshot(namespace, name, node string) *workspaceapi.SandboxSnapshot {
	return &workspaceapi.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"},
		Status: workspaceapi.SandboxSnapshotStatus{Node: node, Digest: "sha256:aa", Conditions: []metav1.Condition{
			{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken},
		}},
	}
}

func checker() snapshotref.Checker {
	pending := readySnapshot("team-a", "pending", "")
	pending.Status = workspaceapi.SandboxSnapshotStatus{}
	return snapshotref.NewChecker(fakeReader{
		snapshots: map[string]*workspaceapi.SandboxSnapshot{
			"team-a/snap":    readySnapshot("team-a", "snap", "node-1"),
			"team-b/snap":    readySnapshot("team-b", "snap", "node-2"),
			"team-a/pending": pending,
		},
		sandboxes: map[string]map[string]string{
			"team-a/bot":      {},
			"team-a/restored": {workspaceapi.AnnotationFromSnapshot: "snap"},
			"team-a/waiting":  {workspaceapi.AnnotationFromSnapshot: "pending"},
			"team-a/released": {workspaceapi.AnnotationFromSnapshot: "snap", workspaceapi.AnnotationSuspendReleased: `{"node":"node-2","snapshotId":"suspend-1"}`},
		},
	})
}

func from(name string) map[string]string {
	return map[string]string{workspaceapi.AnnotationFromSnapshot: name}
}

func TestCheckSandbox_AllowsAReadySnapshotOfItsOwnNamespace(t *testing.T) {
	c := checker()
	for _, annotations := range []map[string]string{{}, from("snap")} {
		refusal, err := c.CheckSandbox(t.Context(), "team-a", annotations, nil)
		require.NoError(t, err)
		assert.Empty(t, refusal, annotations)
	}
}

func TestCheckSandbox_RefusesASnapshotOfAnotherNamespace(t *testing.T) {
	c := checker()
	refusal, err := c.CheckSandbox(t.Context(), "team-a", from("team-b/snap"), nil)
	require.NoError(t, err)
	assert.Contains(t, refusal, "only from a SandboxSnapshot of its own namespace")

	refusal, err = c.CheckSandbox(t.Context(), "team-c", from("snap"), nil)
	require.NoError(t, err)
	assert.Contains(t, refusal, "SandboxSnapshot team-c/snap is not found", "a name is looked up in the Sandbox's own namespace alone")
}

func TestCheckSandbox_RefusesASnapshotNotReadyAndAName(t *testing.T) {
	c := checker()
	for name, want := range map[string]string{"pending": "is not ready", "Not_A_Name": "is not a SandboxSnapshot's name"} {
		refusal, err := c.CheckSandbox(t.Context(), "team-a", from(name), nil)
		require.NoError(t, err)
		assert.Contains(t, refusal, want, name)
	}
}

func TestCheckSandbox_RefusesAChangeOfTheAnnotationAfterTheCreate(t *testing.T) {
	c := checker()
	refusal, err := c.CheckSandbox(t.Context(), "team-a", from("snap"), from("snap"))
	require.NoError(t, err)
	assert.Empty(t, refusal, "left as it was")
	for _, pair := range [][2]map[string]string{{from("snap"), {}}, {{}, from("snap")}, {from("other"), from("snap")}} {
		refusal, err := c.CheckSandbox(t.Context(), "team-a", pair[0], pair[1])
		require.NoError(t, err)
		assert.Contains(t, refusal, "does not change")
	}
}

func TestCheckSnapshot_RefusesASandboxNotInItsNamespace(t *testing.T) {
	c := checker()
	ok := readySnapshot("team-a", "new", "")
	refusal, err := c.CheckSnapshot(t.Context(), ok)
	require.NoError(t, err)
	assert.Empty(t, refusal)

	other := readySnapshot("team-b", "new", "")
	refusal, err = c.CheckSnapshot(t.Context(), other)
	require.NoError(t, err)
	assert.Contains(t, refusal, "Sandbox team-b/bot is not found")
}

func podOwnedBy(sandbox string) *corev1.Pod {
	yes := true
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: sandbox, OwnerReferences: []metav1.OwnerReference{{
		APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Name: sandbox, Controller: &yes,
	}}}}
}

func TestNodeFor_PinsAPodOfASandboxCreatedFromASnapshot(t *testing.T) {
	c := checker()
	node, refusal, err := c.NodeFor(t.Context(), podOwnedBy("restored"))
	require.NoError(t, err)
	assert.Empty(t, refusal)
	assert.Equal(t, "node-1", node)

	for _, pod := range []*corev1.Pod{podOwnedBy("bot"), podOwnedBy("released"), podOwnedBy("gone"), {ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "plain"}}} {
		node, refusal, err := c.NodeFor(t.Context(), pod)
		require.NoError(t, err)
		assert.Empty(t, refusal, pod.Name)
		assert.Empty(t, node, pod.Name)
	}

	_, refusal, err = c.NodeFor(t.Context(), podOwnedBy("waiting"))
	require.NoError(t, err)
	assert.Contains(t, refusal, "is not ready")

	_, _, err = snapshotref.NewChecker(fakeReader{err: errors.New("the API server is unreachable")}).NodeFor(t.Context(), podOwnedBy("restored"))
	assert.Error(t, err)
}

func TestPinToNode_AddsTheNodeToEveryRequiredTerm(t *testing.T) {
	pod := &corev1.Pod{}
	snapshotref.PinToNode(pod, "node-1")
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Len(t, terms, 1)
	assert.Equal(t, []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-1"}}}, terms[0].MatchFields)

	zone := corev1.NodeSelectorRequirement{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}
	pod = &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{zone}}, {MatchExpressions: []corev1.NodeSelectorRequirement{zone}}},
	}}}}}
	snapshotref.PinToNode(pod, "node-1")
	for _, term := range pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		assert.Equal(t, []corev1.NodeSelectorRequirement{zone}, term.MatchExpressions, "each term the Pod had still holds")
		assert.Equal(t, "node-1", term.MatchFields[0].Values[0])
	}
}

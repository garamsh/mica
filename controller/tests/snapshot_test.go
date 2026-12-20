//go:build envtest_real

package tests_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mvmd/controller/internal/snapshotrelease"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

func snapshotSandbox(namespace, name, fromSnapshot string) *sandboxv1beta1.Sandbox {
	s := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	s.Spec.PodTemplate.Spec = corev1.PodSpec{RuntimeClassName: new("mvmd-light"), Containers: []corev1.Container{{Name: "main", Image: "registry.example/bot@sha256:" + sha("bot")}}}
	if fromSnapshot != "" {
		s.Annotations = map[string]string{workspaceapi.AnnotationFromSnapshot: fromSnapshot}
	}
	return s
}

func sha(seed string) string {
	out := []byte{}
	for len(out) < 64 {
		out = append(out, "0123456789abcdef"[len(seed)%16])
		seed += "x"
	}
	return string(out)
}

// TestWebhooks_SandboxSnapshot takes a SandboxSnapshot through its life on a real API server, the
// node's part played as mvm-node plays it: it is refused for a Sandbox not in its namespace, its
// spec does not change, a Sandbox from it waits until it is ready and is refused from another
// namespace, a Pod of that Sandbox is pinned to the node that stores it, and the finalizer holds it
// until the node lets it go.
func TestWebhooks_SandboxSnapshot(t *testing.T) {
	c := startCluster(t, 0, "")
	ctx := context.Background()
	// The node that takes it is held, so its mvm-node, not mvm-controller, lets it go.
	require.NoError(t, c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}))
	require.NoError(t, c.Create(ctx, snapshotSandbox("team-a", "bot", "")))

	orphan := &workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "snap"}, Spec: workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"}}
	err := c.Create(ctx, orphan)
	require.Error(t, err, "team-b holds no Sandbox bot")
	assert.Contains(t, err.Error(), "Sandbox team-b/bot is not found")

	snap := &workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "snap"}, Spec: workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"}}
	require.NoError(t, c.Create(ctx, snap))
	changed := snap.DeepCopy()
	changed.Spec.SandboxName = "other"
	assert.Error(t, c.Update(ctx, changed), "the spec does not change")

	err = c.Create(ctx, snapshotSandbox("team-a", "early", "snap"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not ready")

	// The node takes it: the finalizer, then the status.
	snap.Finalizers = []string{workspaceapi.SnapshotFinalizer}
	require.NoError(t, c.Update(ctx, snap))
	snap.Status = workspaceapi.SandboxSnapshotStatus{Node: "node-1", Handler: "mvmd-light", SnapshotID: "sandbox-snapshot-" + string(snap.UID), Digest: "sha256:" + sha("snap"), ImageDigest: "sha256:" + sha("bot")}
	meta.SetStatusCondition(&snap.Status.Conditions, metav1.Condition{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken, Message: "stored on node node-1"})
	require.NoError(t, c.Status().Update(ctx, snap))

	err = c.Create(ctx, snapshotSandbox("team-b", "copy", "team-a/snap"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only from a SandboxSnapshot of its own namespace")
	require.NoError(t, c.Create(ctx, snapshotSandbox("team-a", "copy", "snap")))

	copied := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "copy"}, copied))
	copied.Annotations[workspaceapi.AnnotationFromSnapshot] = "other"
	assert.Error(t, c.Update(ctx, copied), "the annotation does not change")

	yes := true
	p := pod("team-a", "copy", "mvmd-light", nil)
	p.Spec.Containers[0].Image = "registry.example/bot@sha256:" + sha("bot")
	p.OwnerReferences = []metav1.OwnerReference{{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: "copy", UID: copied.UID, Controller: &yes}}
	require.NoError(t, c.Create(ctx, p))
	require.NotNil(t, p.Spec.Affinity, "the Pod is pinned")
	terms := p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Len(t, terms, 1)
	assert.Equal(t, []string{"node-1"}, terms[0].MatchFields[0].Values)

	require.NoError(t, c.Delete(ctx, snap))
	held := &workspaceapi.SandboxSnapshot{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(snap), held), "the finalizer holds it")
	require.NotNil(t, held.DeletionTimestamp)
	held.Finalizers = nil
	require.NoError(t, c.Update(ctx, held))
	err = c.Get(ctx, client.ObjectKeyFromObject(snap), held)
	assert.True(t, apierrors.IsNotFound(err), "it goes once the node lets it go: %v", err)
}

// TestWebhooks_SandboxSnapshotOfADeletedNodeIsLetGo deletes SandboxSnapshots taken on Nodes, with
// mvm-controller running as the binary wires it. One whose Node the cluster does not hold is let go
// with the event NodeGone; one whose Node is held is left to that node's mvm-node until the Node is
// deleted, and is then let go (ADR 0169's amendment).
func TestWebhooks_SandboxSnapshotOfADeletedNodeIsLetGo(t *testing.T) {
	c := startCluster(t, 0, "")
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	require.NoError(t, c.Create(ctx, node))
	require.NoError(t, c.Create(ctx, snapshotSandbox("team-a", "bot", "")))
	taken := func(name, node string) client.ObjectKey {
		snap := &workspaceapi.SandboxSnapshot{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, Finalizers: []string{workspaceapi.SnapshotFinalizer}},
			Spec:       workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"},
		}
		require.NoError(t, c.Create(ctx, snap))
		snap.Status = workspaceapi.SandboxSnapshotStatus{Node: node, Handler: "mvmd-light", SnapshotID: "sandbox-snapshot-" + string(snap.UID)}
		require.NoError(t, c.Status().Update(ctx, snap))
		return client.ObjectKeyFromObject(snap)
	}
	gone := func(key client.ObjectKey) func() bool {
		return func() bool { return apierrors.IsNotFound(c.Get(ctx, key, &workspaceapi.SandboxSnapshot{})) }
	}
	onHeld, onAbsent := taken("on-held", "node-1"), taken("on-absent", "node-2")

	// The controller looks at them one at a time, in the order of their deletes: once it let
	// go the second, it has looked at the first.
	require.NoError(t, c.Delete(ctx, &workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: onHeld.Namespace, Name: onHeld.Name}}))
	require.NoError(t, c.Delete(ctx, &workspaceapi.SandboxSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: onAbsent.Namespace, Name: onAbsent.Name}}))
	require.Eventually(t, gone(onAbsent), 30*time.Second, 100*time.Millisecond, "the SandboxSnapshot of a Node the cluster does not hold is let go")
	require.Eventually(t, func() bool {
		var list eventsv1.EventList
		require.NoError(t, c.List(ctx, &list, client.InNamespace("team-a")))
		for _, e := range list.Items {
			if e.Reason == snapshotrelease.ReasonNodeGone && e.Regarding.Name == onAbsent.Name {
				return true
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "the event NodeGone is recorded on it")
	held := &workspaceapi.SandboxSnapshot{}
	require.NoError(t, c.Get(ctx, onHeld, held), "while its Node is held, the finalizer holds it")
	require.NotNil(t, held.DeletionTimestamp, "the setup: it is being deleted")

	require.NoError(t, c.Delete(ctx, node))
	require.Eventually(t, gone(onHeld), 30*time.Second, 100*time.Millisecond, "once its Node is deleted, it is let go")
}

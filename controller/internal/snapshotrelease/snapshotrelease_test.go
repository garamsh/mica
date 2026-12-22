package snapshotrelease_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/garamsh/mica/controller/internal/snapshotrelease"
	"github.com/garamsh/mica/lib/workspaceapi"
)

func node(name string) *corev1.Node {
	n := &corev1.Node{}
	n.Name = name
	return n
}

// deleting is a SandboxSnapshot being deleted, held by the node agent's
// finalizer, whose snapshot was taken on node.
func deleting(name, node string) *workspaceapi.SandboxSnapshot {
	now := metav1.Now()
	return &workspaceapi.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "team-a", Name: name, DeletionTimestamp: &now,
			Finalizers: []string{workspaceapi.SnapshotFinalizer},
		},
		Spec:   workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"},
		Status: workspaceapi.SandboxSnapshotStatus{Node: node, SnapshotID: "sandbox-snapshot-" + name},
	}
}

// reconcileBoundTo runs the Reconciler for each SandboxSnapshot the watch of
// n enqueues, as the Node watch does.
func reconcileBoundTo(t *testing.T, r *snapshotrelease.Reconciler, n *corev1.Node) {
	t.Helper()
	for _, req := range r.BoundTo(t.Context(), n) {
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
}

func held(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "team-a", Name: name}, &workspaceapi.SandboxSnapshot{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

// When a Node is deleted, each SandboxSnapshot being deleted whose snapshot
// was taken on it is let go, with an event naming the node. While the Node is
// held, and for a SandboxSnapshot of a node still held, its node agent lets it
// go, and the controller leaves it.
func TestASandboxSnapshotOfADeletedNodeIsLetGo(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workspaceapi.AddToScheme(scheme))
	gone, kept := node("node-a"), node("node-b")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		gone, kept, deleting("of-a", "node-a"), deleting("of-b", "node-b"),
	).Build()
	recorder := events.NewFakeRecorder(10)
	r := &snapshotrelease.Reconciler{Client: c, Events: recorder}

	reconcileBoundTo(t, r, gone)
	assert.True(t, held(t, c, "of-a"), "while its node is held, the SandboxSnapshot is its node agent's to let go")

	require.NoError(t, c.Delete(t.Context(), gone))
	reconcileBoundTo(t, r, gone)
	assert.False(t, held(t, c, "of-a"), "the SandboxSnapshot of the deleted node is let go")
	select {
	case e := <-recorder.Events:
		assert.Contains(t, e, snapshotrelease.ReasonNodeGone)
		assert.Contains(t, e, "node-a")
	case <-time.After(time.Second):
		t.Fatal("no event is recorded")
	}

	for _, n := range []*corev1.Node{gone, kept} {
		reconcileBoundTo(t, r, n)
	}
	_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "team-a", Name: "of-b"}})
	require.NoError(t, err)
	assert.True(t, held(t, c, "of-b"), "a SandboxSnapshot of a node still held is left to its node agent")
}

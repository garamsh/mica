// Package snapshotrelease lets go a SandboxSnapshot being deleted whose node
// the cluster no longer holds. The node agent that took its snapshot takes the
// finalizer off once it deleted the snapshot; with its node gone none will,
// and the snapshot went with the node (ADR 0169's amendment).
package snapshotrelease

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// ReasonNodeGone is the reason of the event recorded on a SandboxSnapshot
// whose finalizer the controller took off.
const ReasonNodeGone = "NodeGone"

// Reconciler takes the node agent's finalizer off each SandboxSnapshot being
// deleted whose status names a node the cluster no longer holds, and records
// an event on it saying so.
type Reconciler struct {
	Client client.Client
	Events events.EventRecorder
}

// Reconcile looks at one SandboxSnapshot.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	snap := &workspaceapi.SandboxSnapshot{}
	if err := r.Client.Get(ctx, req.NamespacedName, snap); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if snap.DeletionTimestamp == nil || !snap.HasFinalizer() || snap.Status.Node == "" {
		return reconcile.Result{}, nil
	}
	err := r.Client.Get(ctx, client.ObjectKey{Name: snap.Status.Node}, nodeMeta())
	if err == nil {
		// Its node agent deletes the snapshot and takes the finalizer off.
		return reconcile.Result{}, nil
	}
	if !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("read node %s: %w", snap.Status.Node, err)
	}
	patch := client.MergeFromWithOptions(snap.DeepCopy(), client.MergeFromWithOptimisticLock{})
	snap.Finalizers = slices.DeleteFunc(snap.Finalizers, func(f string) bool { return f == workspaceapi.SnapshotFinalizer })
	if err := r.Client.Patch(ctx, snap, patch); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	r.Events.Eventf(snap, nil, corev1.EventTypeNormal, ReasonNodeGone, "Release",
		"node %s is no longer in the cluster and its snapshot went with it; the finalizer is taken off", snap.Status.Node)
	return reconcile.Result{}, nil
}

// SetupWithManager runs the Reconciler for every SandboxSnapshot, and for
// those bound to a Node again when that Node changes or is deleted. Nodes are
// watched by their metadata alone.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("snapshotrelease").
		For(&workspaceapi.SandboxSnapshot{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.BoundTo), builder.OnlyMetadata).
		Complete(r)
}

// BoundTo answers the SandboxSnapshots whose status names node.
func (r *Reconciler) BoundTo(ctx context.Context, node client.Object) []reconcile.Request {
	var list workspaceapi.SandboxSnapshotList
	if err := r.Client.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the SandboxSnapshots bound to a node", "node", node.GetName())
		return nil
	}
	var out []reconcile.Request
	for _, s := range list.Items {
		if s.Status.Node == node.GetName() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&s)})
		}
	}
	return out
}

// nodeMeta is a Node read by its metadata alone, as it is watched.
func nodeMeta() *metav1.PartialObjectMetadata {
	n := &metav1.PartialObjectMetadata{}
	n.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))
	return n
}

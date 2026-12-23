// Package suspendrelease lets a Sandbox go from the node that holds its memory
// once its podTemplate no longer declares what that memory's VM was made from.
// A node agent does not restore such memory, and the pin it left on the
// podTemplate would hold the next Pod to a node for nothing, with no agent to
// take it off while that node is down (ADR 0225).
package suspendrelease

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/tools/events"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// ReasonDiscarded is the reason of the event recorded on a Sandbox the
// controller released, the one a node agent records as it discards a suspend
// snapshot.
const ReasonDiscarded = "SuspendSnapshotDiscarded"

// PodsWatched selects the Pods the manager's cache is to hold for this
// Reconciler: those the Sandbox controller labels as a Sandbox's.
func PodsWatched() (cache.ByObject, error) {
	sandboxes, err := labels.NewRequirement(sandboxNameHashLabel, selection.Exists, nil)
	if err != nil {
		return cache.ByObject{}, err
	}
	return cache.ByObject{Label: labels.NewSelector().Add(*sandboxes)}, nil
}

// sandboxNameHashLabel is the label agent-sandbox's controller puts on each
// Sandbox's Pod.
const sandboxNameHashLabel = "agents.x-k8s.io/sandbox-name-hash"

// Reconciler releases each Sandbox whose podTemplate changed from what its
// suspend snapshot was taken of, while no Pod of it is scheduled: it takes the
// suspend annotation and the pin off, and deletes a Pod made with the pin that
// is not scheduled, so that the Sandbox controller makes it again without. It
// never deletes a scheduled Pod, whose node decides what to restore.
type Reconciler struct {
	Client client.Client
	// Pods reads Pods from the API server: they are watched by their metadata
	// alone.
	Pods   client.Reader
	Events events.EventRecorder
}

// Reconcile looks at one Sandbox.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	box := &sandboxv1beta1.Sandbox{}
	if err := r.Client.Get(ctx, req.NamespacedName, box); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if box.DeletionTimestamp != nil {
		return reconcile.Result{}, nil
	}
	if _, ok := box.Annotations[workspaceapi.AnnotationSuspendSnapshot]; ok {
		return reconcile.Result{}, r.release(ctx, box)
	}
	released, err := workspaceapi.ParseSuspendReleased(box.Annotations[workspaceapi.AnnotationSuspendReleased])
	if err != nil {
		// No annotation, or one that is not this controller's.
		return reconcile.Result{}, nil
	}
	if suspendpin.Pinned(suspendpin.RequiredTerms(box.Spec.PodTemplate.Spec.Affinity), released.Node) {
		return reconcile.Result{}, nil
	}
	pod, err := r.podOf(ctx, box)
	if err != nil || pod == nil || !waitsFor(pod, released.Node) {
		return reconcile.Result{}, err
	}
	// The preconditions refuse the delete of a Pod scheduled since it was read.
	err = r.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	if err := client.IgnoreNotFound(err); err != nil {
		return reconcile.Result{}, fmt.Errorf("delete Pod %s, made with the pin to node %s: %w", pod.Name, released.Node, err)
	}
	return reconcile.Result{}, nil
}

// release takes box's suspend annotation and pin off if its podTemplate
// changed and no Pod of it is scheduled. The patch that does leaves
// AnnotationSuspendReleased, whose own update looks at the Pod.
func (r *Reconciler) release(ctx context.Context, box *sandboxv1beta1.Sandbox) error {
	named, err := workspaceapi.ParseSuspendSnapshot(box.Annotations[workspaceapi.AnnotationSuspendSnapshot])
	if err != nil || !suspendpin.Comparable(named.TemplateDigest) {
		// An annotation without a digest this release takes says nothing of
		// what changed.
		return nil
	}
	now, err := suspendpin.TemplateDigest(box.Spec.PodTemplate.Spec)
	if err != nil {
		return fmt.Errorf("digest the podTemplate: %w", err)
	}
	if now == named.TemplateDigest {
		return nil
	}
	pod, err := r.podOf(ctx, box)
	if err != nil || pod != nil && pod.Spec.NodeName != "" {
		return err
	}
	patch := client.MergeFromWithOptions(box.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(box.Annotations, workspaceapi.AnnotationSuspendSnapshot)
	box.Annotations[workspaceapi.AnnotationSuspendReleased] = workspaceapi.SuspendReleased{Node: named.Node, SnapshotID: named.SnapshotID}.String()
	if err := unpin(&box.Spec.PodTemplate.Spec, named); err != nil {
		return err
	}
	if err := r.Client.Patch(ctx, box, patch); err != nil {
		return client.IgnoreNotFound(err)
	}
	r.Events.Eventf(box, nil, corev1.EventTypeWarning, ReasonDiscarded, "Release",
		"the podTemplate no longer declares what suspend snapshot %s on node %s was taken of; it is not restored, and the pin to the node is taken off", named.SnapshotID, named.Node)
	return nil
}

// podOf answers box's Pod, by the name the Sandbox controller gives it, or nil
// when it has none.
func (r *Reconciler) podOf(ctx context.Context, box *sandboxv1beta1.Sandbox) (*corev1.Pod, error) {
	name := box.Name
	if tracked := box.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]; tracked != "" {
		name = tracked
	}
	pod := &corev1.Pod{}
	if err := r.Pods.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(pod, box) {
		return nil, nil
	}
	return pod, nil
}

// waitsFor says whether pod is one not scheduled that requires node's pin.
func waitsFor(pod *corev1.Pod, node string) bool {
	return pod.Spec.NodeName == "" && pod.DeletionTimestamp == nil &&
		suspendpin.Pinned(suspendpin.RequiredTerms(pod.Spec.Affinity), node)
}

// unpin takes the pin of named's node out of spec's required node affinity,
// putting back what it replaced, and takes the requirement whole when nothing
// else was required.
func unpin(spec *corev1.PodSpec, named workspaceapi.SuspendSnapshot) error {
	terms := suspendpin.RequiredTerms(spec.Affinity)
	if len(terms) == 0 {
		return nil
	}
	var original []corev1.NodeSelectorTerm
	if len(named.TermsBeforePin) > 0 {
		if err := json.Unmarshal(named.TermsBeforePin, &original); err != nil {
			return fmt.Errorf("the terms before the pin in %s: %w", workspaceapi.AnnotationSuspendSnapshot, err)
		}
	}
	required := &spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if rest := suspendpin.Restore(terms, original, named.Node); len(rest) > 0 {
		(*required).NodeSelectorTerms = rest
	} else {
		*required = nil
	}
	return nil
}

// SetupWithManager runs the Reconciler for every Sandbox, and for the Sandbox
// of a Pod again when that Pod changes. Pods are watched by their metadata
// alone, and the manager's cache holds those of Sandboxes (PodsWatched).
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("suspendrelease").
		For(&sandboxv1beta1.Sandbox{}).
		Owns(&corev1.Pod{}, builder.OnlyMetadata).
		Complete(r)
}

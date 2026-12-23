// Package snapshotref judges the references to a SandboxSnapshot that admission sees: a
// SandboxSnapshot's own Sandbox, a Sandbox's annotation naming the SandboxSnapshot it is created
// from, and the node a Pod restored from one has to run on (ADR 0118 item 8, ADR 0169).
package snapshotref

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// ErrNotFound is an object the API server does not hold.
var ErrNotFound = errors.New("not found")

// sandboxGroup and sandboxKind are agent-sandbox's Sandbox, a Pod's controlling owner.
const (
	sandboxGroup = "agents.x-k8s.io"
	sandboxKind  = "Sandbox"
)

// Reader reads, from the API server, what the references are judged by.
type Reader interface {
	// SandboxSnapshot reads one, or answers ErrNotFound.
	SandboxSnapshot(ctx context.Context, namespace, name string) (*workspaceapi.SandboxSnapshot, error)
	// SandboxAnnotations reads a Sandbox's annotations, or answers ErrNotFound.
	SandboxAnnotations(ctx context.Context, namespace, name string) (map[string]string, error)
}

// Checker judges SandboxSnapshot references through a Reader.
type Checker struct {
	reader Reader
}

// NewChecker returns a Checker reading through reader.
func NewChecker(reader Reader) Checker {
	return Checker{reader: reader}
}

// CheckSnapshot answers why a new SandboxSnapshot is refused: its Sandbox is not in its namespace.
// An empty refusal allows it.
func (c Checker) CheckSnapshot(ctx context.Context, snap *workspaceapi.SandboxSnapshot) (string, error) {
	_, err := c.reader.SandboxAnnotations(ctx, snap.Namespace, snap.Spec.SandboxName)
	if errors.Is(err, ErrNotFound) {
		return fmt.Sprintf("spec.sandboxName: Sandbox %s/%s is not found; a SandboxSnapshot is of a Sandbox of its own namespace", snap.Namespace, snap.Spec.SandboxName), nil
	}
	return "", err
}

// CheckSandbox answers why a Sandbox's create or update is refused for its annotation
// workspaceapi.AnnotationFromSnapshot: on a create it names no SandboxSnapshot of the Sandbox's
// own namespace that is ready; on an update it changed, since the Sandbox was already created.
// old is nil on a create. An empty refusal allows it.
func (c Checker) CheckSandbox(ctx context.Context, namespace string, annotations, old map[string]string) (string, error) {
	name, named := annotations[workspaceapi.AnnotationFromSnapshot]
	if old != nil {
		was, wasNamed := old[workspaceapi.AnnotationFromSnapshot]
		if named != wasNamed || name != was {
			return fmt.Sprintf("metadata.annotations[%s]: it is set when the Sandbox is created and does not change", workspaceapi.AnnotationFromSnapshot), nil
		}
		return "", nil
	}
	if !named {
		return "", nil
	}
	field := fmt.Sprintf("metadata.annotations[%s]", workspaceapi.AnnotationFromSnapshot)
	if strings.Contains(name, "/") {
		return field + ": a Sandbox is created only from a SandboxSnapshot of its own namespace; give the SandboxSnapshot's name alone", nil
	}
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return fmt.Sprintf("%s: %q is not a SandboxSnapshot's name: %s", field, name, strings.Join(msgs, "; ")), nil
	}
	snap, err := c.reader.SandboxSnapshot(ctx, namespace, name)
	if errors.Is(err, ErrNotFound) {
		return fmt.Sprintf("%s: SandboxSnapshot %s/%s is not found", field, namespace, name), nil
	}
	if err != nil {
		return "", err
	}
	if refusal := notRestorable(snap); refusal != "" {
		return field + ": " + refusal, nil
	}
	return "", nil
}

// notRestorable answers why a Sandbox cannot be created from snap now, or empty.
func notRestorable(snap *workspaceapi.SandboxSnapshot) string {
	switch {
	case snap.DeletionTimestamp != nil:
		return fmt.Sprintf("SandboxSnapshot %s/%s is being deleted", snap.Namespace, snap.Name)
	case !snap.Ready():
		return fmt.Sprintf("SandboxSnapshot %s/%s is not ready", snap.Namespace, snap.Name)
	case snap.Status.Node == "":
		return fmt.Sprintf("SandboxSnapshot %s/%s names no node", snap.Namespace, snap.Name)
	}
	return ""
}

// NodeFor answers the node a new Pod has to run on because its controlling Sandbox is created
// from a SandboxSnapshot, which is stored on that node; empty when its owner is no Sandbox or
// names none or had its suspend snapshot released. A Sandbox that names a SandboxSnapshot that
// cannot be restored now refuses the Pod.
func (c Checker) NodeFor(ctx context.Context, pod *corev1.Pod) (node, refusal string, err error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != sandboxKind || !strings.HasPrefix(owner.APIVersion, sandboxGroup+"/") {
		return "", "", nil
	}
	annotations, err := c.reader.SandboxAnnotations(ctx, pod.Namespace, owner.Name)
	if errors.Is(err, ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	name, ok := annotations[workspaceapi.AnnotationFromSnapshot]
	// A Sandbox whose suspend snapshot was released is not restored from its
	// SandboxSnapshot, so nothing holds it to that one's node (ADR 0225).
	if _, released := annotations[workspaceapi.AnnotationSuspendReleased]; !ok || released {
		return "", "", nil
	}
	snap, err := c.reader.SandboxSnapshot(ctx, pod.Namespace, name)
	if errors.Is(err, ErrNotFound) {
		return "", fmt.Sprintf("Sandbox %s/%s is created from SandboxSnapshot %s, which is not found", pod.Namespace, owner.Name, name), nil
	}
	if err != nil {
		return "", "", err
	}
	if refusal := notRestorable(snap); refusal != "" {
		return "", fmt.Sprintf("Sandbox %s/%s is created from it, and %s", pod.Namespace, owner.Name, refusal), nil
	}
	return snap.Status.Node, "", nil
}

// PinToNode makes pod schedulable only on node, by a required node affinity term on the node's
// name added to each term the Pod already has, so every term it had still has to hold.
func PinToNode(pod *corev1.Pod, node string) {
	pin := corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := pod.Spec.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil || len(na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) == 0 {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{}}}
	}
	terms := na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		terms[i].MatchFields = append(terms[i].MatchFields, pin)
	}
}

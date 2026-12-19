package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// The annotations suspend-node writes (ADR 0188 item 9).
const (
	// AnnotationSuspendedForNode, on a Sandbox, names the node whose reboot
	// suspend-node made the Sandbox Suspended for, so resume-node sets
	// Running again only the Sandboxes it suspended.
	AnnotationSuspendedForNode = "mvmd.garam.sh/suspended-for-node"
	// AnnotationCordonedForReboot, on a Node, records that suspend-node
	// cordoned it, so resume-node uncordons only a node it cordoned.
	AnnotationCordonedForReboot = "mvmd.garam.sh/cordoned-for-reboot"
)

const (
	operatingModeRunning = "Running"
	// reasonSuspendSnapshotFailed is the event the node agent records on a
	// Sandbox whose VM it could not keep (ADR 0187).
	reasonSuspendSnapshotFailed = "SuspendSnapshotFailed"
	sandboxGroup                = "agents.x-k8s.io"
)

var sandboxResource = schema.GroupVersionResource{Group: sandboxGroup, Version: "v1beta1", Resource: "sandboxes"}

// Suspend makes the running Sandboxes of a node Suspended before its reboot,
// and Running again after.
type Suspend struct {
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	Out     io.Writer
	// Poll is how often a wait reads the cluster again.
	Poll time.Duration
}

// suspending is a Sandbox suspend-node suspended and the Pod it waits on, if
// one still runs.
type suspending struct {
	namespace, name string
	pod             types.UID
	podName         string
}

func (s suspending) String() string { return s.namespace + "/" + s.name }

// SuspendNode cordons node, recording that it did, marks each running
// Sandbox whose Pod of an mvmd RuntimeClass runs there and sets it Suspended,
// so ADR 0187 keeps its VM on the node's disk, and waits until each such Pod
// is gone and its Sandbox names its snapshot. It answers an error naming each
// Sandbox that did not get there within timeout, with its last
// SuspendSnapshotFailed event.
func (s Suspend) SuspendNode(ctx context.Context, node string, timeout time.Duration) error {
	n, err := s.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read node %s: %w", node, err)
	}
	_, ours := n.Annotations[AnnotationCordonedForReboot]
	switch {
	case n.Spec.Unschedulable && ours:
		s.say("node %s is cordoned by an earlier suspend-node; resume-node uncordons it", node)
	case n.Spec.Unschedulable:
		s.say("node %s was cordoned already; resume-node leaves it cordoned", node)
	default:
		patch := map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{AnnotationCordonedForReboot: "true"}},
			"spec":     map[string]any{"unschedulable": true},
		}
		if err := s.patchNode(ctx, node, patch); err != nil {
			return err
		}
		s.say("cordoned node %s", node)
	}

	targets, err := s.running(ctx, node)
	if err != nil {
		return err
	}
	var errs []error
	var waiting []suspending
	for _, t := range targets {
		patch := map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{AnnotationSuspendedForNode: node}},
			"spec":     map[string]any{"operatingMode": workspaceapi.OperatingModeSuspended},
		}
		if err := s.patchSandbox(ctx, t.namespace, t.name, patch); err != nil {
			errs = append(errs, err)
			continue
		}
		s.say("suspending Sandbox %s", t)
		waiting = append(waiting, t)
	}

	deadline := time.Now().Add(timeout)
	for len(waiting) > 0 {
		var left []suspending
		for _, t := range waiting {
			done, err := s.suspended(ctx, t)
			if err != nil {
				return err
			}
			if !done {
				left = append(left, t)
			}
		}
		waiting = left
		if len(waiting) == 0 || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.Poll):
		}
	}
	for _, t := range waiting {
		errs = append(errs, fmt.Errorf("Sandbox %s was not suspended within %s: %s", t, timeout, s.lastFailure(ctx, t)))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	s.say("node %s holds no running Sandbox of mvmd; reboot it, then run mvmctl cluster resume-node %s", node, node)
	return nil
}

// ResumeNode sets every Sandbox suspend-node marked for node Running again
// and removes the mark, and uncordons the node if suspend-node cordoned it.
// ADR 0187's pin brings each Pod back to the node, where its VM is restored.
func (s Suspend) ResumeNode(ctx context.Context, node string) error {
	list, err := s.Dynamic.Resource(sandboxResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the Sandboxes: %w", err)
	}
	var errs []error
	for _, sb := range list.Items {
		if sb.GetAnnotations()[AnnotationSuspendedForNode] != node {
			continue
		}
		patch := map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{AnnotationSuspendedForNode: nil}},
			"spec":     map[string]any{"operatingMode": operatingModeRunning},
		}
		if err := s.patchSandbox(ctx, sb.GetNamespace(), sb.GetName(), patch); err != nil {
			errs = append(errs, err)
			continue
		}
		s.say("resumed Sandbox %s/%s", sb.GetNamespace(), sb.GetName())
	}
	n, err := s.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("read node %s: %w", node, err))...)
	}
	if _, ok := n.Annotations[AnnotationCordonedForReboot]; ok {
		patch := map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{AnnotationCordonedForReboot: nil}},
			"spec":     map[string]any{"unschedulable": false},
		}
		if err := s.patchNode(ctx, node, patch); err != nil {
			errs = append(errs, err)
		} else {
			s.say("uncordoned node %s", node)
		}
	} else if n.Spec.Unschedulable {
		s.say("node %s stays cordoned: suspend-node did not cordon it", node)
	}
	return errors.Join(errs...)
}

// running finds, once each, the Sandboxes suspend-node waits on: each running
// Sandbox whose Pod of an mvmd RuntimeClass runs on node, and each Sandbox an
// earlier suspend-node marked for node, whatever its mode, so a run again
// after a timeout or a failed snapshot waits for or reports it again.
func (s Suspend) running(ctx context.Context, node string) ([]suspending, error) {
	classes, err := s.Kube.NodeV1().RuntimeClasses().List(ctx, metav1.ListOptions{LabelSelector: labelPartOf + "=mvmd"})
	if err != nil {
		return nil, fmt.Errorf("list the RuntimeClasses: %w", err)
	}
	mvmd := map[string]bool{}
	for _, c := range classes.Items {
		mvmd[c.Name] = true
	}
	pods, err := s.Kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String()})
	if err != nil {
		return nil, fmt.Errorf("list the Pods of node %s: %w", node, err)
	}
	found := map[string]suspending{}
	for _, p := range pods.Items {
		if p.Spec.NodeName != node || p.Spec.RuntimeClassName == nil || !mvmd[*p.Spec.RuntimeClassName] || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		owner := sandboxOwner(p)
		if owner == "" {
			continue
		}
		if _, ok := found[p.Namespace+"/"+owner]; ok {
			continue
		}
		sb, err := s.Dynamic.Resource(sandboxResource).Namespace(p.Namespace).Get(ctx, owner, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read Sandbox %s/%s: %w", p.Namespace, owner, err)
		}
		mode, _, _ := unstructured.NestedString(sb.Object, "spec", "operatingMode")
		if mode != "" && mode != operatingModeRunning && sb.GetAnnotations()[AnnotationSuspendedForNode] != node {
			continue
		}
		found[p.Namespace+"/"+owner] = suspending{namespace: p.Namespace, name: owner, pod: p.UID, podName: p.Name}
	}
	marked, err := s.Dynamic.Resource(sandboxResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the Sandboxes: %w", err)
	}
	for _, sb := range marked.Items {
		key := sb.GetNamespace() + "/" + sb.GetName()
		if _, ok := found[key]; !ok && sb.GetAnnotations()[AnnotationSuspendedForNode] == node {
			found[key] = suspending{namespace: sb.GetNamespace(), name: sb.GetName()}
		}
	}
	out := slices.Collect(maps.Values(found))
	slices.SortFunc(out, func(a, b suspending) int { return strings.Compare(a.String(), b.String()) })
	return out, nil
}

// sandboxOwner is the name of the Sandbox that owns a Pod, or "".
func sandboxOwner(p corev1.Pod) string {
	for _, o := range p.OwnerReferences {
		if o.Kind == "Sandbox" && strings.HasPrefix(o.APIVersion, sandboxGroup+"/") {
			return o.Name
		}
	}
	return ""
}

// suspended answers whether a Sandbox's Pod is gone and the Sandbox names the
// snapshot its VM was written to.
func (s Suspend) suspended(ctx context.Context, t suspending) (bool, error) {
	if t.podName != "" {
		p, err := s.Kube.CoreV1().Pods(t.namespace).Get(ctx, t.podName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return false, fmt.Errorf("read Pod %s/%s: %w", t.namespace, t.podName, err)
		case p.UID == t.pod:
			return false, nil
		}
	}
	sb, err := s.Dynamic.Resource(sandboxResource).Namespace(t.namespace).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("read Sandbox %s: %w", t, err)
	}
	_, ok := sb.GetAnnotations()[workspaceapi.AnnotationSuspendSnapshot]
	return ok, nil
}

// lastFailure is the message of a Sandbox's last SuspendSnapshotFailed
// event, or what is known without one.
func (s Suspend) lastFailure(ctx context.Context, t suspending) string {
	events, err := s.Kube.CoreV1().Events(t.namespace).List(ctx, metav1.ListOptions{FieldSelector: fields.Set{"involvedObject.kind": "Sandbox", "involvedObject.name": t.name, "reason": reasonSuspendSnapshotFailed}.String()})
	if err != nil {
		return fmt.Sprintf("its events could not be read: %v", err)
	}
	var last *corev1.Event
	for i, e := range events.Items {
		if e.InvolvedObject.Kind != "Sandbox" || e.InvolvedObject.Name != t.name || e.Reason != reasonSuspendSnapshotFailed {
			continue
		}
		if last == nil || eventTime(e).After(eventTime(*last)) {
			last = &events.Items[i]
		}
	}
	if last == nil {
		return "no " + reasonSuspendSnapshotFailed + " event; its Pod has not ended or the node agent has not written its snapshot yet"
	}
	return reasonSuspendSnapshotFailed + ": " + last.Message
}

// eventTime is when an event last happened.
func eventTime(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

func (s Suspend) patchNode(ctx context.Context, node string, patch map[string]any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if _, err := s.Kube.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch node %s: %w", node, err)
	}
	return nil
}

func (s Suspend) patchSandbox(ctx context.Context, namespace, name string, patch map[string]any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if _, err := s.Dynamic.Resource(sandboxResource).Namespace(namespace).Patch(ctx, name, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch Sandbox %s/%s: %w", namespace, name, err)
	}
	return nil
}

func (s Suspend) say(format string, args ...any) {
	_, _ = fmt.Fprintf(s.Out, format+"\n", args...)
}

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

	"github.com/garamsh/mvmd/lib/release"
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
	// Shipped is what the release of this mvmctl ships, the upgrade a
	// suspended node is taken to be about to get.
	Shipped Shipped
}

// suspending is a Sandbox a command waits on and, where suspend-node suspended
// it, the Pod it waits to end, if one still runs.
type suspending struct {
	namespace, name string
	pod             types.UID
	podName         string
	handler         string
	// replaced says how the VM's VMM differs from the node's, empty where the
	// node agent does not say it does.
	replaced string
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
	s.warnVMMs(ctx, *n, targets)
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

	waiting, err = s.wait(ctx, waiting, timeout, s.suspended)
	if err != nil {
		return err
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

// warnVMMs says which VMs node n would not restore once suspended, since they
// run in a VMM it has replaced, and which VMs, saved on it or about to be, are
// not restored once it runs this mvmctl's release, or that it cannot tell. It
// warns and no more, so nothing it fails to read stops the suspension.
func (s Suspend) warnVMMs(ctx context.Context, n corev1.Node, targets []suspending) {
	for _, t := range targets {
		if t.replaced != "" {
			s.say("warning: Sandbox %s is not restored once suspended: %s; its next Pod starts once its annotation %s is taken off, and boots cold", t, t.replaced, workspaceapi.AnnotationSuspendSnapshot)
		}
	}
	if s.Shipped.VMMs == nil {
		s.say("warning: cannot tell whether the VMs of node %s are restored after an upgrade: %s", n.Name, s.Shipped.Problem)
		return
	}
	node := Node{Name: n.Name}
	agent, err := s.agentOf(ctx, n.Name)
	if err != nil {
		node.VMMs.Problem = err.Error()
	} else {
		node.VMMs = vmmsOf(n, agent)
	}
	if now, err := release.Parse(agent.Release); err == nil {
		if to, err := release.Parse(s.Shipped.Release); err == nil && release.Compare(now, to) > 0 {
			s.say("warning: cannot tell whether the VMs of node %s are restored after an upgrade: its node agent is of %s, newer than this mvmctl of %s", n.Name, agent.Release, s.Shipped.Release)
			return
		}
	}
	saved, problem := savedVMs(ctx, s.Kube, s.Dynamic)
	node.Saved, node.SavedProblem = saved[n.Name], problem
	for _, t := range targets {
		listed := slices.ContainsFunc(node.Saved, func(v SavedVM) bool { return strings.HasPrefix(v.What, "Sandbox "+t.String()+" ") })
		if t.podName != "" && !listed {
			node.Saved = append(node.Saved, SavedVM{What: "Sandbox " + t.String() + " (to be suspended)", Handler: t.handler})
		}
	}
	warnings := vmmWarnings(node, s.Shipped)
	for _, w := range warnings {
		s.say("warning: %s", w)
	}
	if len(warnings) > 0 {
		s.say("%s", vmmAdvice)
	}
}

// agentOf reads the release of the node agent on a node, empty where none
// runs there.
func (s Suspend) agentOf(ctx context.Context, node string) (Part, error) {
	pods, err := s.Kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: labelName + "=" + agentName})
	if err != nil {
		return Part{}, fmt.Errorf("list the node agents' Pods: %w", err)
	}
	for _, p := range pods.Items {
		if p.Spec.NodeName == node {
			return labelled("the node agent on "+node, p.Labels), nil
		}
	}
	return Part{}, nil
}

// wait reads the cluster every Poll until done answers true for each of
// waiting or timeout passes, and answers those left.
func (s Suspend) wait(ctx context.Context, waiting []suspending, timeout time.Duration, done func(context.Context, suspending) (bool, error)) ([]suspending, error) {
	deadline := time.Now().Add(timeout)
	for {
		var left []suspending
		for _, t := range waiting {
			ok, err := done(ctx, t)
			if err != nil {
				return nil, err
			}
			if !ok {
				left = append(left, t)
			}
		}
		waiting = left
		if len(waiting) == 0 || time.Now().After(deadline) {
			return waiting, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.Poll):
		}
	}
}

// ResumeNode sets every Sandbox suspend-node marked for node Running again,
// uncordons the node if suspend-node cordoned it, and waits until each
// Sandbox's Pod runs, which ADR 0187's pin brings back to the node, where its
// VM is restored. A Sandbox keeps its mark until its Pod runs, so a run again
// waits for it again. It answers an error naming each Sandbox whose Pod did
// not run within timeout, with why (ADR 0210).
func (s Suspend) ResumeNode(ctx context.Context, node string, timeout time.Duration) error {
	list, err := s.Dynamic.Resource(sandboxResource).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the Sandboxes: %w", err)
	}
	var errs []error
	var waiting []suspending
	for _, sb := range list.Items {
		if sb.GetAnnotations()[AnnotationSuspendedForNode] != node {
			continue
		}
		patch := map[string]any{"spec": map[string]any{"operatingMode": operatingModeRunning}}
		if err := s.patchSandbox(ctx, sb.GetNamespace(), sb.GetName(), patch); err != nil {
			errs = append(errs, err)
			continue
		}
		s.say("resuming Sandbox %s/%s", sb.GetNamespace(), sb.GetName())
		waiting = append(waiting, suspending{namespace: sb.GetNamespace(), name: sb.GetName()})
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
		s.say("node %s stays cordoned: suspend-node did not cordon it; no Pod is scheduled on it until you uncordon it", node)
	}

	waiting, err = s.wait(ctx, waiting, timeout, s.resumed)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, t := range waiting {
		errs = append(errs, fmt.Errorf("Sandbox %s does not run %s after it was resumed: %s", t, timeout, s.whyNotRunning(ctx, t)))
	}
	return errors.Join(errs...)
}

// resumed answers whether a Sandbox's Pod runs, and takes suspend-node's mark
// off the Sandbox once it does.
func (s Suspend) resumed(ctx context.Context, t suspending) (bool, error) {
	pod, err := s.podOf(ctx, t)
	if err != nil {
		return false, err
	}
	if pod == nil || pod.Status.Phase != corev1.PodRunning {
		return false, nil
	}
	if err := s.patchSandbox(ctx, t.namespace, t.name, map[string]any{"metadata": map[string]any{"annotations": map[string]any{AnnotationSuspendedForNode: nil}}}); err != nil {
		return false, err
	}
	s.say("Sandbox %s runs", t)
	return true, nil
}

// podOf is the Pod a Sandbox runs as, or nil while it has none but one that
// is being deleted.
func (s Suspend) podOf(ctx context.Context, t suspending) (*corev1.Pod, error) {
	pods, err := s.Kube.CoreV1().Pods(t.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list the Pods of namespace %s: %w", t.namespace, err)
	}
	for i, p := range pods.Items {
		if sandboxOwner(p) == t.name && p.DeletionTimestamp == nil {
			return &pods.Items[i], nil
		}
	}
	return nil, nil
}

// whyNotRunning is the last Warning event of a Sandbox's Pod, such as the
// kubelet's of a container the node agent refused, or what is known without
// one.
func (s Suspend) whyNotRunning(ctx context.Context, t suspending) string {
	pod, err := s.podOf(ctx, t)
	if err != nil {
		return err.Error()
	}
	if pod == nil {
		return "it has no Pod"
	}
	last, err := s.lastEvent(ctx, t.namespace, fields.Set{"involvedObject.kind": "Pod", "involvedObject.name": pod.Name}, func(e corev1.Event) bool {
		return e.InvolvedObject.Kind == "Pod" && e.InvolvedObject.UID == pod.UID && e.Type == corev1.EventTypeWarning
	})
	if err != nil {
		return fmt.Sprintf("its Pod %s is %s, whose events could not be read: %v", pod.Name, pod.Status.Phase, err)
	}
	if last == nil {
		return fmt.Sprintf("its Pod %s is %s with no Warning event", pod.Name, pod.Status.Phase)
	}
	return fmt.Sprintf("its Pod %s is %s: %s: %s", pod.Name, pod.Status.Phase, last.Reason, last.Message)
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
		found[p.Namespace+"/"+owner] = suspending{namespace: p.Namespace, name: owner, pod: p.UID, podName: p.Name, handler: *p.Spec.RuntimeClassName, replaced: vmmReplaced(*sb)}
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
	last, err := s.lastEvent(ctx, t.namespace, fields.Set{"involvedObject.kind": "Sandbox", "involvedObject.name": t.name, "reason": reasonSuspendSnapshotFailed}, func(e corev1.Event) bool {
		return e.InvolvedObject.Kind == "Sandbox" && e.InvolvedObject.Name == t.name && e.Reason == reasonSuspendSnapshotFailed
	})
	if err != nil {
		return fmt.Sprintf("its events could not be read: %v", err)
	}
	if last == nil {
		return "no " + reasonSuspendSnapshotFailed + " event; its Pod has not ended or the node agent has not written its snapshot yet"
	}
	return reasonSuspendSnapshotFailed + ": " + last.Message
}

// lastEvent is the latest event of a namespace that selector selects and
// match accepts, or nil.
func (s Suspend) lastEvent(ctx context.Context, namespace string, selector fields.Set, match func(corev1.Event) bool) (*corev1.Event, error) {
	events, err := s.Kube.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	var last *corev1.Event
	for i, e := range events.Items {
		if match(e) && (last == nil || eventTime(e).After(eventTime(*last))) {
			last = &events.Items[i]
		}
	}
	return last, nil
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

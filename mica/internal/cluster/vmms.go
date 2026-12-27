package cluster

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// The Sandbox condition the node agent writes while a VM sleeps, and its
// reason for one on the node's disk (ADR 0167).
const (
	conditionSleep     = "sandbox.garam.sh/Sleep"
	reasonNodeSnapshot = "NodeSnapshot"
)

// vmmAdvice is what an operator does about the VMs a warning names. A VM
// asleep on the disk is refused at every wake, and its Sandbox's controller
// makes a deleted Pod again.
const vmmAdvice = "before the upgrade, run each Sandbox named and copy its work out of it; after it, a Suspended Sandbox boots cold once its annotation " + workspaceapi.AnnotationSuspendSnapshot + " is taken off, one asleep on disk once its Pod is deleted, and a SandboxSnapshot has to be taken again"

var snapshotResource = schema.GroupVersionResource{Group: workspaceapi.GroupVersion.Group, Version: workspaceapi.GroupVersion.Version, Resource: "sandboxsnapshots"}

// Shipped is a release and the VMMs it ships, by name. VMMs is nil where they
// are not known, and Problem says why.
type Shipped struct {
	Release string
	VMMs    map[string][]string
	Problem string
}

// ShippedBy answers what release tag ships, as far as this mica knows it.
func ShippedBy(tag string) Shipped {
	vmms, err := release.ShippedVMMs(tag)
	if err != nil {
		return Shipped{Release: tag, Problem: err.Error()}
	}
	return Shipped{Release: tag, VMMs: vmms}
}

// NodeVMMs are the VMMs of a node, by handler, as its node agent wrote them.
// Handlers is nil where they are not known, and Problem says why.
type NodeVMMs struct {
	Handlers map[string]release.VMM
	Problem  string
}

// SavedVM is a VM whose memory is on a node's disk, or is about to be.
type SavedVM struct {
	// What names it, such as "Sandbox ws/a (suspended)".
	What    string
	Handler string
}

// vmmsOf reads the VMMs agent wrote on its Node n. Those another release's
// node agent wrote are not taken: one from before the annotation leaves what
// it finds.
func vmmsOf(n corev1.Node, agent Part) NodeVMMs {
	value, ok := n.Annotations[release.AnnotationNodeVMMs]
	if !ok {
		return NodeVMMs{Problem: "its node agent is too old to write its VMMs' versions on the Node; compare version in /usr/lib/mica/vmm/*/vmm.json of the two releases' mica-node images"}
	}
	v, err := release.ParseNodeVMMs(value)
	switch {
	case err != nil:
		return NodeVMMs{Problem: err.Error()}
	case len(v.Handlers) == 0:
		return NodeVMMs{Problem: "its node agent names no handler in " + release.AnnotationNodeVMMs}
	case !release.Same(v.Release, agent.Release):
		return NodeVMMs{Problem: fmt.Sprintf("the VMMs' versions on the Node were written by a node agent of release %q, not by the one running, of %q", v.Release, agent.Release)}
	}
	return NodeVMMs{Handlers: v.Handlers}
}

// savedVMs reads the VMs saved on each node: those of Suspended Sandboxes,
// those asleep on the node's disk under a running Pod, and SandboxSnapshots.
// They serve a warning, so what cannot be read stops nothing: the string says
// what is missing and why, and is empty where nothing is.
func savedVMs(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface) (map[string][]SavedVM, string) {
	saved := map[string][]SavedVM{}
	var problems []string
	sandboxes, err := listAll(ctx, dyn, sandboxResource)
	if err != nil {
		problems = append(problems, fmt.Sprintf("list the Sandboxes: %v", err))
	}
	asleep := map[string]bool{}
	for _, sb := range sandboxes {
		name := sb.GetNamespace() + "/" + sb.GetName()
		// A value that names no snapshot is of no saved VM.
		if s, err := workspaceapi.ParseSuspendSnapshot(sb.GetAnnotations()[workspaceapi.AnnotationSuspendSnapshot]); err == nil {
			saved[s.Node] = append(saved[s.Node], SavedVM{What: "Sandbox " + name + " (suspended)", Handler: s.Handler})
			continue
		}
		asleep[name] = asleepOnDisk(sb)
	}
	pods, err := cs.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("list the Pods: %v", err))
		pods = &corev1.PodList{}
	}
	for _, p := range pods.Items {
		if name := p.Namespace + "/" + sandboxOwner(p); asleep[name] && p.Spec.RuntimeClassName != nil {
			saved[p.Spec.NodeName] = append(saved[p.Spec.NodeName], SavedVM{What: "Sandbox " + name + " (asleep on disk)", Handler: *p.Spec.RuntimeClassName})
		}
	}
	snapshots, err := listAll(ctx, dyn, snapshotResource)
	if err != nil {
		problems = append(problems, fmt.Sprintf("list the SandboxSnapshots: %v", err))
	}
	for _, u := range snapshots {
		var s workspaceapi.SandboxSnapshot
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &s); err != nil {
			problems = append(problems, fmt.Sprintf("read SandboxSnapshot %s/%s: %v", u.GetNamespace(), u.GetName(), err))
			continue
		}
		if s.Ready() {
			saved[s.Status.Node] = append(saved[s.Status.Node], SavedVM{What: "SandboxSnapshot " + s.Namespace + "/" + s.Name, Handler: s.Status.Handler})
		}
	}
	return saved, strings.Join(problems, "; ")
}

// vmmReplaced is what the node agent says of a Sandbox whose VM runs in a VMM
// of another version than its node's, empty where it says nothing.
func vmmReplaced(sb unstructured.Unstructured) string {
	c := conditionOf(sb, release.ConditionVMMReplaced)
	if c["status"] != string(metav1.ConditionTrue) {
		return ""
	}
	message, _ := c["message"].(string)
	return message
}

// asleepOnDisk answers whether a Sandbox's VM sleeps on its node's disk.
func asleepOnDisk(sb unstructured.Unstructured) bool {
	c := conditionOf(sb, conditionSleep)
	return c["status"] == string(metav1.ConditionTrue) && c["reason"] == reasonNodeSnapshot
}

// conditionOf is a Sandbox's condition of a type, nil for none.
func conditionOf(sb unstructured.Unstructured, kind string) map[string]any {
	conditions, _, _ := unstructured.NestedSlice(sb.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == kind {
			return m
		}
	}
	return nil
}

// listAll lists a resource in every namespace, none where the cluster does not
// serve it.
func listAll(ctx context.Context, dyn dynamic.Interface, r schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	list, err := dyn.Resource(r).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// vmmWarnings are the reasons a VM saved on node n is not restored once n is
// upgraded to a release, or that this cannot be told, each naming the VMs. It
// is empty where the release restores every version a handler's VMM saves or
// restores.
func vmmWarnings(n Node, to Shipped) []string {
	if n.VMMs.Handlers == nil {
		return []string{cannotTell(n, to, n.VMMs.Problem, n.Saved)}
	}
	handlers := map[string][]SavedVM{}
	for h := range n.VMMs.Handlers {
		handlers[h] = nil
	}
	for _, s := range n.Saved {
		handlers[s.Handler] = append(handlers[s.Handler], s)
	}
	var out []string
	for _, h := range slices.Sorted(maps.Keys(handlers)) {
		saved := handlers[h]
		now := n.VMMs.Handlers[h]
		next, ships := to.VMMs[now.Name]
		switch {
		case now.Name == "":
			out = append(out, cannotTell(n, to, "its node agent has no answer of handler "+h+" that names its VMM", saved))
		case !ships:
			out = append(out, cannotTell(n, to, fmt.Sprintf("handler %s runs %s %s, which that release does not name", h, now.Name, now.Version), saved))
		case !slices.Contains(next, now.Version):
			out = append(out, fmt.Sprintf("node %s: handler %s runs %s %s and %s ships %s: a VM saved before the upgrade is not restored after it, nor is one started before it and suspended after; %s", n.Name, h, now.Name, now.Version, to.Release, strings.Join(next, " and "), named(saved, n.SavedProblem)))
		default:
			// The node may hold VMs an earlier version saved, which the target
			// has to restore too. Which of the VMs named it saved is not known.
			if lost := slices.DeleteFunc(slices.Clone(now.Restores), func(v string) bool { return slices.Contains(next, v) }); len(lost) > 0 {
				out = append(out, fmt.Sprintf("node %s: handler %s restores VMs %s %s saved and %s does not: one of them saved by that version is not restored after the upgrade; %s", n.Name, h, now.Name, strings.Join(lost, " or "), to.Release, named(saved, n.SavedProblem)))
			}
		}
	}
	return out
}

func cannotTell(n Node, to Shipped, why string, saved []SavedVM) string {
	return fmt.Sprintf("node %s: cannot tell whether a saved VM is restored after the upgrade to %s: %s; %s", n.Name, to.Release, why, named(saved, n.SavedProblem))
}

func named(saved []SavedVM, problem string) string {
	if problem != "" {
		problem = "cannot tell every VM saved there: " + problem
	}
	if len(saved) == 0 {
		return cmp.Or(problem, "none is saved there now")
	}
	names := make([]string, 0, len(saved))
	for _, s := range saved {
		names = append(names, s.What)
	}
	slices.Sort(names)
	s := "saved there: " + strings.Join(names, ", ")
	if problem != "" {
		s += "; " + problem
	}
	return s
}

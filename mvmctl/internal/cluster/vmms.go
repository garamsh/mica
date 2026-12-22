package cluster

import (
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

	"github.com/garamsh/mvmd/lib/release"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// The Sandbox condition the node agent writes while a VM sleeps, and its
// reason for one on the node's disk (ADR 0167).
const (
	conditionSleep     = "sandbox.garam.sh/Sleep"
	reasonNodeSnapshot = "NodeSnapshot"
)

// vmmAdvice is what an operator does about the VMs a warning names.
const vmmAdvice = "before the upgrade, run each Sandbox named and save its work to a volume; after it, a Suspended Sandbox boots cold once its annotation " + workspaceapi.AnnotationSuspendSnapshot + " is taken off, and a SandboxSnapshot has to be taken again"

var snapshotResource = schema.GroupVersionResource{Group: workspaceapi.GroupVersion.Group, Version: workspaceapi.GroupVersion.Version, Resource: "sandboxsnapshots"}

// Shipped is a release and the VMMs it ships, by name. VMMs is nil where they
// are not known, and Problem says why.
type Shipped struct {
	Release string
	VMMs    map[string]string
	Problem string
}

// ShippedBy answers what release tag ships, as far as this mvmctl knows it.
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
		return NodeVMMs{Problem: "its node agent is too old to write its VMMs' versions on the Node; compare version in /usr/lib/mvmd/vmm/*/vmm.json of the two releases' mvm-node images"}
	}
	v, err := release.ParseNodeVMMs(value)
	switch {
	case err != nil:
		return NodeVMMs{Problem: err.Error()}
	case !release.Same(v.Release, agent.Release):
		return NodeVMMs{Problem: fmt.Sprintf("the VMMs' versions on the Node were written by a node agent of release %q, not by the one running, of %q", v.Release, agent.Release)}
	}
	return NodeVMMs{Handlers: v.Handlers}
}

// savedVMs reads the VMs saved on each node: those of Suspended Sandboxes,
// those asleep on the node's disk under a running Pod, and SandboxSnapshots.
func savedVMs(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface) (map[string][]SavedVM, error) {
	saved := map[string][]SavedVM{}
	sandboxes, err := listAll(ctx, dyn, sandboxResource)
	if err != nil {
		return nil, fmt.Errorf("list the Sandboxes: %w", err)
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
		return nil, fmt.Errorf("list the Pods: %w", err)
	}
	for _, p := range pods.Items {
		if name := p.Namespace + "/" + sandboxOwner(p); asleep[name] && p.Spec.RuntimeClassName != nil {
			saved[p.Spec.NodeName] = append(saved[p.Spec.NodeName], SavedVM{What: "Sandbox " + name + " (asleep on disk)", Handler: *p.Spec.RuntimeClassName})
		}
	}
	snapshots, err := listAll(ctx, dyn, snapshotResource)
	if err != nil {
		return nil, fmt.Errorf("list the SandboxSnapshots: %w", err)
	}
	for _, u := range snapshots {
		var s workspaceapi.SandboxSnapshot
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &s); err != nil {
			return nil, fmt.Errorf("read SandboxSnapshot %s/%s: %w", u.GetNamespace(), u.GetName(), err)
		}
		if s.Ready() {
			saved[s.Status.Node] = append(saved[s.Status.Node], SavedVM{What: "SandboxSnapshot " + s.Namespace + "/" + s.Name, Handler: s.Status.Handler})
		}
	}
	return saved, nil
}

// asleepOnDisk answers whether a Sandbox's VM sleeps on its node's disk.
func asleepOnDisk(sb unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(sb.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == conditionSleep && m["status"] == string(metav1.ConditionTrue) && m["reason"] == reasonNodeSnapshot
	})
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
// is empty where every handler's VMM stays at its version.
func vmmWarnings(n Node, to Shipped) []string {
	if n.VMMs.Handlers == nil {
		return []string{cannotTell(n.Name, to, n.VMMs.Problem, n.Saved)}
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
		now, answered := n.VMMs.Handlers[h]
		next, ships := to.VMMs[now.Name]
		switch {
		case !answered:
			out = append(out, cannotTell(n.Name, to, "its node agent wrote no VMM of handler "+h, saved))
		case !ships:
			out = append(out, cannotTell(n.Name, to, fmt.Sprintf("handler %s runs %s %s, which that release does not name", h, now.Name, now.Version), saved))
		case next != now.Version:
			out = append(out, fmt.Sprintf("node %s: handler %s runs %s %s and %s ships %s: a VM saved before the upgrade is not restored after it, nor is one started before it and suspended after; %s", n.Name, h, now.Name, now.Version, to.Release, next, named(saved)))
		}
	}
	return out
}

func cannotTell(node string, to Shipped, why string, saved []SavedVM) string {
	return fmt.Sprintf("node %s: cannot tell whether a saved VM is restored after the upgrade to %s: %s; %s", node, to.Release, why, named(saved))
}

func named(saved []SavedVM) string {
	if len(saved) == 0 {
		return "none is saved there now"
	}
	names := make([]string, 0, len(saved))
	for _, s := range saved {
		names = append(names, s.What)
	}
	slices.Sort(names)
	return "saved there: " + strings.Join(names, ", ")
}

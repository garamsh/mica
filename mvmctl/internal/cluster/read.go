package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/garamsh/mvmd/lib/release"
)

// The labels of mvmd's chart (ADR 0188 item 6) and the group of its CRDs.
const (
	labelVersion = "app.kubernetes.io/version"
	labelPartOf  = "app.kubernetes.io/part-of"
	labelName    = "app.kubernetes.io/name"
	group        = "sandbox.garam.sh"
	// gatewayName and agentName are the chart's DaemonSets of the gateway and
	// the node agent, the latter also its Pods' name label.
	gatewayName = "sluice"
	agentName   = "mvm-node"
)

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// Read reads the releases of mvmd's parts on a cluster, and each node's VMMs
// and saved VMs.
func Read(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface) (State, error) {
	var s State
	crds, err := dyn.Resource(crdResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return State{}, fmt.Errorf("list the CRDs: %w", err)
	}
	for _, c := range crds.Items {
		if g, _, _ := unstructured.NestedString(c.Object, "spec", "group"); g != group {
			continue
		}
		s.CRDs = append(s.CRDs, labelled("CRD "+c.GetName(), c.GetLabels()))
	}
	slices.SortFunc(s.CRDs, func(a, b Part) int { return strings.Compare(a.Name, b.Name) })

	mine := metav1.ListOptions{LabelSelector: labelPartOf + "=mvmd"}
	classes, err := cs.NodeV1().RuntimeClasses().List(ctx, mine)
	if err != nil {
		return State{}, fmt.Errorf("list the RuntimeClasses: %w", err)
	}
	s.Controller = controller(classes.Items)

	sets, err := cs.AppsV1().DaemonSets(metav1.NamespaceAll).List(ctx, mine)
	if err != nil {
		return State{}, fmt.Errorf("list the DaemonSets: %w", err)
	}
	for _, d := range sets.Items {
		if d.Name == gatewayName {
			g := labelled("the gateway", d.Labels)
			s.Gateway = &g
		}
	}

	pods, err := cs.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: labelName + "=" + agentName})
	if err != nil {
		return State{}, fmt.Errorf("list the node agents' Pods: %w", err)
	}
	agents := map[string]corev1.Pod{}
	for _, p := range pods.Items {
		if p.Spec.NodeName != "" {
			agents[p.Spec.NodeName] = p
		}
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return State{}, fmt.Errorf("list the Nodes: %w", err)
	}
	saved, err := savedVMs(ctx, cs, dyn)
	if err != nil {
		return State{}, err
	}
	for _, n := range nodes.Items {
		pod, hasAgent := agents[n.Name]
		window := windowOf(n)
		if !hasAgent && window == nil {
			continue
		}
		node := Node{Name: n.Name, Window: window, Talos: strings.HasPrefix(n.Status.NodeInfo.OSImage, "Talos")}
		if hasAgent {
			node.Agent = labelled("the node agent on "+n.Name, pod.Labels)
		} else {
			node.Agent = Part{Name: "the node agent on " + n.Name, Problem: "no Pod of " + agentName + " runs on the node"}
		}
		node.VMMs, node.Saved = vmmsOf(n, node.Agent), saved[n.Name]
		s.Nodes = append(s.Nodes, node)
	}
	slices.SortFunc(s.Nodes, func(a, b Node) int { return strings.Compare(a.Name, b.Name) })
	return s, nil
}

// labelled is a part read from its release label.
func labelled(name string, labels map[string]string) Part {
	p := Part{Name: name, Release: labels[labelVersion]}
	if p.Release == "" {
		p.Problem = "it carries no " + labelVersion + " label; install a chart that writes it"
	}
	return p
}

// controller is mvm-controller's release, the annotation it writes on each of
// its RuntimeClasses: read only where every one carries the same.
func controller(classes []nodev1.RuntimeClass) Part {
	p := Part{Name: "mvm-controller"}
	if len(classes) == 0 {
		p.Problem = "the cluster has no RuntimeClass of mvmd"
		return p
	}
	seen := map[string]bool{}
	for _, c := range classes {
		seen[c.Annotations[release.AnnotationControllerRelease]] = true
	}
	switch {
	case seen[""]:
		p.Problem = "a RuntimeClass of mvmd carries no " + release.AnnotationControllerRelease + " annotation; mvm-controller writes it at its start"
	case len(seen) > 1:
		p.Problem = "the RuntimeClasses of mvmd carry different releases, as while mvm-controller is being replaced"
	default:
		for r := range seen {
			p.Release = r
		}
	}
	return p
}

// windowOf is a Node's release window condition, or nil.
func windowOf(n corev1.Node) *Window {
	for _, c := range n.Status.Conditions {
		if string(c.Type) == release.ConditionReleaseWindow {
			return &Window{Status: string(c.Status), Reason: c.Reason, Message: c.Message}
		}
	}
	return nil
}

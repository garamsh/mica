// Package cluster is mvmctl's reading of a Kubernetes cluster that runs mvmd,
// through the operator's kubeconfig: the order an upgrade replaces mvmd's parts
// in (ADR 0120 item 6, ADR 0188 item 8), and a node's Sandboxes suspended
// across its reboot (ADR 0188 item 9). It reads and writes only what mvmd's
// chart installed and what its Sandboxes are; it upgrades and reboots nothing.
package cluster

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/garamsh/mvmd/lib/release"
)

// State is what a cluster's parts are, as read from it. A Release left empty
// was not readable, and Problem says why.
type State struct {
	// CRDs are mvmd's own CustomResourceDefinitions, each by its release
	// label.
	CRDs []Part
	// Controller is mvm-controller, by the annotation it writes on its
	// RuntimeClasses.
	Controller Part
	// Gateway is the egress gateway's DaemonSet by its release label, or nil
	// where the chart installed none.
	Gateway *Part
	// Nodes are the nodes a node agent runs on.
	Nodes []Node
}

// Part is one part of mvmd and its release.
type Part struct {
	Name    string
	Release string
	Problem string
}

// Node is a node mvmd runs on: its node agent, by its Pod's release label, and
// its window with its shim and the controller, by the Node's condition.
type Node struct {
	Name  string
	Agent Part
	// Window is the node's release window condition, or nil where the Node
	// carries none.
	Window *Window
	// Talos is a node whose OS is Talos, which an upgrade reboots.
	Talos bool
	// VMMs are the VMMs of the node's handlers, and Saved the VMs saved on it.
	VMMs  NodeVMMs
	Saved []SavedVM
	// SavedProblem is why Saved may lack some, empty where it is whole.
	SavedProblem string
}

// Window is a Node's release window condition.
type Window struct {
	Status  string
	Reason  string
	Message string
}

// Step is one step of an upgrade, in the order it is taken.
type Step struct {
	Title string
	// Present is the release the step's part runs now, or what keeps it from
	// being read.
	Present string
	// Note is what the operator does around the step, such as suspending a
	// node that reboots.
	Note string
}

// Plan is an upgrade's steps in order, the reasons it is refused, and what it
// loses or may lose, which refuses nothing (ADR 0211).
type Plan struct {
	Target   string
	Steps    []Step
	Refusals []string
	Warnings []string
}

// entry is a part's release at a step, for checking the order.
type entry struct {
	step int
	what string
	rel  release.Parsed
	tag  string
}

// NewPlan orders the upgrade of s to the release target: the CRDs, then the
// controller and its webhook, then the gateway, then each node. It refuses the
// upgrade where a later step runs a newer release than an earlier one, where a
// node agent is more than one minor behind target, where a node's window is
// False, where a release is not readable, and where target is older than the
// CRDs. A rollback within the window is the previous chart, which this does
// not check. It warns of each node whose VMMs change their version, where the
// VMs saved are not restored after.
func NewPlan(s State, shipped Shipped) (Plan, error) {
	target := shipped.Release
	to, err := release.Parse(target)
	if err != nil {
		return Plan{}, fmt.Errorf("--to: %w", err)
	}
	p := Plan{Target: target}
	var order []entry
	read := func(step int, part Part) (release.Parsed, bool) {
		if part.Release == "" {
			p.Refusals = append(p.Refusals, fmt.Sprintf("the release of %s cannot be read: %s", part.Name, part.Problem))
			return release.Parsed{}, false
		}
		r, err := release.Parse(part.Release)
		if err != nil {
			p.Refusals = append(p.Refusals, fmt.Sprintf("the release of %s cannot be read: %v", part.Name, err))
			return release.Parsed{}, false
		}
		order = append(order, entry{step: step, what: part.Name, rel: r, tag: part.Release})
		return r, true
	}

	if len(s.CRDs) == 0 {
		p.Refusals = append(p.Refusals, "the release of mvmd's CRDs cannot be read: the cluster has no CRD of sandbox.garam.sh")
	}
	var crds []string
	for _, c := range s.CRDs {
		r, ok := read(0, c)
		if ok && release.Compare(to, r) < 0 {
			p.Refusals = append(p.Refusals, fmt.Sprintf("the target %s is older than %s of %s; a rollback within the window is the previous chart, which this does not check", target, c.Name, c.Release))
		}
		crds = append(crds, present(c))
	}
	slices.Sort(crds)
	p.Steps = append(p.Steps, Step{Title: "CRDs", Present: joinDistinct(crds)})

	read(1, s.Controller)
	p.Steps = append(p.Steps, Step{Title: "controller and webhook", Present: present(s.Controller)})

	if s.Gateway != nil {
		read(2, *s.Gateway)
		p.Steps = append(p.Steps, Step{Title: "gateway", Present: present(*s.Gateway)})
	}

	for _, n := range s.Nodes {
		step := Step{Title: "node " + n.Name, Present: "node agent " + present(n.Agent)}
		if r, ok := read(3, n.Agent); ok && release.Compare(r, to) <= 0 {
			if err := release.Behind(n.Agent.Release, target); err != nil {
				p.Refusals = append(p.Refusals, fmt.Sprintf("%s is more than one minor release behind the target %s and would fall out of its controller's window; upgrade it to within one minor of the target first", n.Agent.Name, target))
			}
		}
		switch {
		case n.Window == nil:
			p.Refusals = append(p.Refusals, fmt.Sprintf("the release of node %s's shim cannot be read: the Node carries no %s condition", n.Name, release.ConditionReleaseWindow))
		case n.Window.Status == "False":
			p.Refusals = append(p.Refusals, fmt.Sprintf("node %s is outside its release window (%s): %s", n.Name, n.Window.Reason, n.Window.Message))
		default:
			step.Present += ", window " + n.Window.Reason
		}
		if n.Talos {
			step.Title += " (rebooting)"
			step.Note = fmt.Sprintf("Talos reboots this node: run mvmctl cluster suspend-node %s before its upgrade and mvmctl cluster resume-node %s after", n.Name, n.Name)
		}
		p.Steps = append(p.Steps, step)
		if shipped.VMMs != nil {
			p.Warnings = append(p.Warnings, vmmWarnings(n, shipped)...)
		}
	}
	switch {
	case shipped.VMMs == nil:
		p.Warnings = []string{fmt.Sprintf("cannot tell whether the VMs saved on the nodes are restored after the upgrade: %s; run the mvmctl of %s", shipped.Problem, target)}
	case len(p.Warnings) > 0:
		p.Warnings = append(p.Warnings, vmmAdvice)
	}

	for i, later := range order {
		for _, earlier := range order[:i] {
			if earlier.step < later.step && release.Compare(later.rel, earlier.rel) > 0 {
				p.Refusals = append(p.Refusals, fmt.Sprintf("%s of %s is newer than %s of %s, which is upgraded before it", later.what, later.tag, earlier.what, earlier.tag))
			}
		}
	}
	return p, nil
}

// present is a part's release, or why it is not known.
func present(p Part) string {
	if p.Release == "" {
		return "(not readable)"
	}
	return p.Release
}

// joinDistinct joins the distinct values of a sorted slice.
func joinDistinct(s []string) string { return strings.Join(slices.Compact(s), ", ") }

// Print writes the plan's steps in order, its warnings and its refusals, and
// answers an error naming how many refusals there are when there is one.
func (p Plan) Print(w io.Writer) error {
	_, _ = fmt.Fprintf(w, "upgrade to %s, in this order:\n", p.Target)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for i, s := range p.Steps {
		_, _ = fmt.Fprintf(tw, "%d.\t%s\t%s\n", i+1, s.Title, s.Present)
		if s.Note != "" {
			_, _ = fmt.Fprintf(tw, "\t\t%s\n", s.Note)
		}
	}
	_ = tw.Flush()
	if len(p.Warnings) > 0 {
		_, _ = fmt.Fprintln(w, "warnings, which refuse nothing:")
		for _, s := range p.Warnings {
			_, _ = fmt.Fprintf(w, "- %s\n", s)
		}
	}
	if len(p.Refusals) == 0 {
		return nil
	}
	_, _ = fmt.Fprintln(w, "refused:")
	for _, r := range p.Refusals {
		_, _ = fmt.Fprintf(w, "- %s\n", r)
	}
	return fmt.Errorf("the upgrade to %s is refused for %d reason(s) above (ADR 0188 item 8)", p.Target, len(p.Refusals))
}

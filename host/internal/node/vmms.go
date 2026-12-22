package node

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/garamsh/mvmd/lib/release"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// NodeAnnotator sets one annotation of a Node.
type NodeAnnotator interface {
	SetNodeAnnotation(ctx context.Context, name, key, value string) error
}

// VMMReporter writes on the Node the VMM each handler's mvmd starts and
// restores VMs with, which mvmctl compares with a release's before an upgrade
// (ADR 0211).
type VMMReporter struct {
	release  string
	runtimes Runtimes
	nodes    NodeAnnotator
	node     string
	interval time.Duration
	log      *slog.Logger
	// known is each handler's VMM as its mvmd last answered.
	known map[string]release.VMM
}

// NewVMMReporter answers the reporter of a node agent of release self on the
// Node named node; an interval of 0 is DefaultWindowInterval.
func NewVMMReporter(self string, runtimes Runtimes, nodes NodeAnnotator, node string, interval time.Duration, log *slog.Logger) *VMMReporter {
	if interval == 0 {
		interval = DefaultWindowInterval
	}
	return &VMMReporter{release: self, runtimes: runtimes, nodes: nodes, node: node, interval: interval, log: log, known: map[string]release.VMM{}}
}

// Run reports at start and every interval until ctx ends: a handler's mvmd can
// be replaced while the node agent runs, and the Node made again without the
// annotation.
func (r *VMMReporter) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		r.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pass asks each handler's mvmd for its VMM and writes them, whether they
// changed or not: the API server stores nothing for a patch that changes
// nothing. A handler that does not answer keeps the VMM it last answered.
func (r *VMMReporter) pass(ctx context.Context) {
	for handler, runtime := range r.runtimes {
		info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
		if err != nil {
			r.log.Warn("read a handler's VMM", "handler", handler, "error", err)
			continue
		}
		// A node's mvmd serves one Driver (docs/architecture/driver.md).
		for _, d := range info.GetDrivers() {
			r.known[handler] = release.VMM{Name: d.GetDriver().GetName(), Version: d.GetDriver().GetVersion()}
		}
	}
	value := release.NodeVMMs{Release: r.release, Handlers: maps.Clone(r.known)}.String()
	if err := r.nodes.SetNodeAnnotation(ctx, r.node, release.AnnotationNodeVMMs, value); err != nil {
		r.log.Warn("write the handlers' VMMs on the Node", "node", r.node, "error", err)
	}
}

// vmmReplaced says how the VMM a Machine runs in differs from the one its node
// restores Machines with, which then refuses a snapshot of it. It is empty
// where they are the same, for a Machine that runs in none, and for an mvmd of
// a runtime API release before 15, which does not say.
func vmmReplaced(m *v1alpha2.Machine) string {
	runs, restores := m.GetVmmVersion(), m.GetDriver()
	if runs == "" || runs == restores.GetVersion() {
		return ""
	}
	return fmt.Sprintf("it runs in %s %s and the node restores a snapshot of %s alone", restores.GetName(), runs, restores.GetVersion())
}

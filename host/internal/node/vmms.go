package node

import (
	"context"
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
	known   map[string]release.VMM
	written string
}

// NewVMMReporter answers the reporter of a node agent of release self on the
// Node named node; an interval of 0 is DefaultWindowInterval.
func NewVMMReporter(self string, runtimes Runtimes, nodes NodeAnnotator, node string, interval time.Duration, log *slog.Logger) *VMMReporter {
	if interval == 0 {
		interval = DefaultWindowInterval
	}
	return &VMMReporter{release: self, runtimes: runtimes, nodes: nodes, node: node, interval: interval, log: log, known: map[string]release.VMM{}}
}

// Run reports at start and every interval until ctx ends, since a handler's
// mvmd can be replaced while the node agent runs.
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

// pass asks each handler's mvmd for its VMM and writes them when they changed.
// A handler that does not answer keeps the VMM it last answered.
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
	if value == r.written {
		return
	}
	if err := r.nodes.SetNodeAnnotation(ctx, r.node, release.AnnotationNodeVMMs, value); err != nil {
		r.log.Warn("write the handlers' VMMs on the Node", "node", r.node, "error", err)
		return
	}
	r.written = value
}

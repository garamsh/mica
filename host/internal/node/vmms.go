package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	// vmmRetry is how often the VMMReporter asks again after its start while
	// a handler has not answered or the Node was not written.
	vmmRetry = 5 * time.Second
	// vmmGrace is how long a handler that has not answered holds back what
	// the others did.
	vmmGrace = time.Minute
	// vmmTimeout bounds one handler's answer.
	vmmTimeout = 5 * time.Second
)

// NodeAnnotator sets one annotation of a Node.
type NodeAnnotator interface {
	SetNodeAnnotation(ctx context.Context, name, key, value string) error
}

// VMMReporter writes on the Node the VMM each handler's micad starts and
// restores VMs with, which mica compares with a release's before an upgrade
// (ADR 0211).
type VMMReporter struct {
	release  string
	runtimes Runtimes
	nodes    NodeAnnotator
	node     string
	interval time.Duration
	log      *slog.Logger
	// known is each handler's VMM as its micad last answered.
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

// Run reports as soon as every handler's micad has answered, asking again every
// vmmRetry, and at vmmGrace whether they have or not. Then it reports every
// interval until ctx ends: a handler's micad can be replaced while the node
// agent runs, and the Node made again without the annotation.
func (r *VMMReporter) Run(ctx context.Context) {
	start := time.Now()
	for {
		late := time.Since(start) >= vmmGrace
		wait := r.interval
		if !r.pass(ctx, late) && !late {
			wait = min(vmmRetry, r.interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pass asks each handler's micad for its VMM and writes them, whether they
// changed or not: the API server stores nothing for a patch that changes
// nothing. A handler that does not answer keeps the VMM it last answered. One
// that never has holds the write back, so that what an earlier node agent
// wrote stands, until late, when it is written without a VMM. It answers
// whether the VMMs were written.
func (r *VMMReporter) pass(ctx context.Context, late bool) bool {
	handlers := map[string]release.VMM{}
	missing := false
	for handler, runtime := range r.runtimes {
		if vmm, err := vmmOf(ctx, runtime); err != nil {
			r.log.Warn("read a handler's VMM", "handler", handler, "error", err)
		} else {
			r.known[handler] = vmm
		}
		vmm, known := r.known[handler]
		handlers[handler] = vmm
		missing = missing || !known
	}
	if missing && !late {
		return false
	}
	value := release.NodeVMMs{Release: r.release, Handlers: handlers}.String()
	if err := r.nodes.SetNodeAnnotation(ctx, r.node, release.AnnotationNodeVMMs, value); err != nil {
		r.log.Warn("write the handlers' VMMs on the Node", "node", r.node, "error", err)
		return false
	}
	return true
}

// vmmOf asks a handler's micad for its VMM, for vmmTimeout at most, so one that
// hangs keeps no other handler's from being read.
func vmmOf(ctx context.Context, runtime v1alpha2.RuntimeServiceClient) (release.VMM, error) {
	ctx, cancel := context.WithTimeout(ctx, vmmTimeout)
	defer cancel()
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return release.VMM{}, err
	}
	// A node's micad serves one Driver (docs/architecture/driver.md).
	for _, d := range info.GetDrivers() {
		return release.VMM{Name: d.GetDriver().GetName(), Version: d.GetDriver().GetVersion(), Restores: d.GetDriver().GetRestores()}, nil
	}
	return release.VMM{}, errors.New("its micad names no Driver")
}

// vmmReplaced says that a Machine runs in a VMM of a version its node does not
// restore, which then refuses a snapshot of it. It is empty where the node
// restores that version, for a Machine that runs in none, and for a micad of
// a runtime API release before 15, which does not say.
func vmmReplaced(m *v1alpha2.Machine) string {
	runs, restores := m.GetVmmVersion(), m.GetDriver()
	if runs == "" || runs == restores.GetVersion() || slices.Contains(restores.GetRestores(), runs) {
		return ""
	}
	return fmt.Sprintf("it runs in %s %s and the node restores a snapshot of %s alone", restores.GetName(), runs, strings.Join(append([]string{restores.GetVersion()}, restores.GetRestores()...), " or "))
}

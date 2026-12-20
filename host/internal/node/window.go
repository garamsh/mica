package node

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/lib/release"
)

// WindowConditionType is the Node condition the node agent writes on its
// release window with the shim and the controller (ADR 0188).
const WindowConditionType = corev1.NodeConditionType(release.ConditionReleaseWindow)

// The reasons of WindowConditionType.
const (
	ReasonWithinWindow          = "WithinWindow"
	ReasonControllerOutside     = "ControllerOutsideWindow"
	ReasonShimOutside           = "ShimOutsideWindow"
	ReasonReleaseWindowUnstated = "NotChecked"
)

// DefaultWindowInterval is how often the node agent reads the controller's
// release.
const DefaultWindowInterval = 5 * time.Minute

// Window is the node agent's release window: its own release, the shim's it
// last saw, and the controller's, each "" when not known or not stamped. A
// shim outside it is refused at Info; while the controller is outside it, a
// new container is refused, and the VMs held run on.
type Window struct {
	self string
	mu   sync.Mutex
	shim string
	// shimErr and controllerErr are the last refusals, nil within the window.
	shimErr       error
	controller    string
	controllerErr error
}

// NewWindow answers the window of a node agent of release self.
func NewWindow(self string) *Window { return &Window{self: self} }

// Shim records the release of a shim that called Info and answers its refusal,
// nil when the two are at most a minor apart.
func (w *Window) Shim(r string) error {
	err := release.Beside(w.self, r)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shim, w.shimErr = r, err
	return err
}

// Controller records the controller's release.
func (w *Window) Controller(r string) {
	err := release.Behind(w.self, r)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.controller, w.controllerErr = r, err
}

// Refusal answers why a new container is refused, nil when the controller is
// within the window or not known.
func (w *Window) Refusal() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.controllerErr == nil {
		return nil
	}
	return fmt.Errorf("the node agent of %s is outside the release window of mvm-controller of %s: %v; a new container is refused until the node agent is upgraded (ADR 0188)", w.self, w.controller, w.controllerErr)
}

// Condition answers the Node condition's status, reason and message.
func (w *Window) Condition() (corev1.ConditionStatus, string, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	releases := fmt.Sprintf("node agent %s, shim %s, controller %s", orUnstated(w.self), orUnstated(w.shim), orUnstated(w.controller))
	switch {
	case w.controllerErr != nil:
		return corev1.ConditionFalse, ReasonControllerOutside, releases + ": " + w.controllerErr.Error() + "; new containers are refused"
	case w.shimErr != nil:
		return corev1.ConditionFalse, ReasonShimOutside, releases + ": " + w.shimErr.Error() + "; the shim is refused"
	case w.self == "" || w.shim == "" || w.controller == "":
		return corev1.ConditionUnknown, ReasonReleaseWindowUnstated, releases + ": a release not known or not stamped is not checked"
	}
	return corev1.ConditionTrue, ReasonWithinWindow, releases
}

func orUnstated(r string) string {
	if r == "" {
		return "(not known)"
	}
	return r
}

// ControllerReleaseReader reads the annotation AnnotationControllerRelease of
// a RuntimeClass, "" when it has none.
type ControllerReleaseReader interface {
	ControllerRelease(ctx context.Context, runtimeClass string) (string, error)
}

// WindowNodeWriter writes one condition on the Node's status.
type WindowNodeWriter interface {
	SetNodeCondition(ctx context.Context, name string, condition corev1.NodeCondition) error
}

// WindowReporter reads the controller's release from the RuntimeClasses of
// the node's handlers at start and every interval after, and writes the
// window on the Node.
type WindowReporter struct {
	window   *Window
	classes  ControllerReleaseReader
	nodes    WindowNodeWriter
	node     string
	handlers []string
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time
	last     corev1.NodeCondition
}

// NewWindowReporter answers the reporter of window on the Node named node,
// whose handlers' RuntimeClasses carry the controller's release; an interval
// of 0 is DefaultWindowInterval.
func NewWindowReporter(window *Window, classes ControllerReleaseReader, nodes WindowNodeWriter, node string, handlers []string, interval time.Duration, log *slog.Logger) *WindowReporter {
	if interval == 0 {
		interval = DefaultWindowInterval
	}
	return &WindowReporter{window: window, classes: classes, nodes: nodes, node: node, handlers: handlers, interval: interval, log: log, now: time.Now}
}

// Run reports until ctx ends.
func (r *WindowReporter) Run(ctx context.Context) {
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

// pass reads the controller's release, the first of the handlers'
// RuntimeClasses that names one, records it and writes the condition when it
// changed.
func (r *WindowReporter) pass(ctx context.Context) {
	controller, failed := "", false
	for _, h := range r.handlers {
		rel, err := r.classes.ControllerRelease(ctx, h)
		if err != nil {
			r.log.Warn("read the controller's release", "runtime_class", h, "error", err)
			failed = true
			continue
		}
		if rel != "" {
			controller = rel
			break
		}
	}
	if controller == "" && failed {
		// A read that failed is not a controller without a release: the
		// last one known, and its refusal, stand until a read answers.
		return
	}
	r.window.Controller(controller)
	status, reason, message := r.window.Condition()
	if status == r.last.Status && reason == r.last.Reason && message == r.last.Message {
		return
	}
	if status == corev1.ConditionFalse {
		r.log.Warn(message, "node", r.node, "reason", reason)
	}
	cond := corev1.NodeCondition{Type: WindowConditionType, Status: status, Reason: reason, Message: message, LastHeartbeatTime: metav1.NewTime(r.now()), LastTransitionTime: metav1.NewTime(r.now())}
	if status == r.last.Status && !r.last.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = r.last.LastTransitionTime
	}
	if err := r.nodes.SetNodeCondition(ctx, r.node, cond); err != nil {
		r.log.Warn("write the release window on the Node", "node", r.node, "error", err)
		return
	}
	r.last = cond
}

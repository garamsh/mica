package node

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/release"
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

// ShimCurrentConditionType is the Node condition the node agent writes on
// whether the node's shim outlasts a restart of the node agent (ADR 0201).
const ShimCurrentConditionType = corev1.NodeConditionType("mica.garam.sh/ShimCurrent")

// The reasons of ShimCurrentConditionType; ReasonReleaseWindowUnstated is its
// reason too when the shim's release is not known or not stamped.
const (
	ReasonShimCurrent = "ShimOutlastsRestart"
	ReasonShimBehind  = "ShimEndsVMsAtRestart"
)

// RestartSafeShim is the first release whose shim asks the node agent's Wait
// again while the node agent cannot be reached (ADR 0197). With an earlier
// one, containerd takes a restart of the node agent for the exit of every Pod
// on the node and has their VMs stopped once it is back.
const RestartSafeShim = "v0.1.0-dev.15"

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
	// seen is signalled when a shim's Info records a release, so the
	// reporter writes the Node's conditions without waiting for its tick.
	seen chan struct{}
}

// NewWindow answers the window of a node agent of release self.
func NewWindow(self string) *Window { return &Window{self: self, seen: make(chan struct{}, 1)} }

// Shim records the release of a shim that called Info and answers its refusal,
// nil when the two are at most a minor apart.
func (w *Window) Shim(r string) error {
	err := release.Beside(w.self, r)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shim, w.shimErr = r, err
	select {
	case w.seen <- struct{}{}:
	default:
	}
	return err
}

// ShimRelease answers the release of the shim that last called Info, "" when
// none did or it was not stamped.
func (w *Window) ShimRelease() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.shim
}

// ShimCurrent answers the status, reason and message of
// ShimCurrentConditionType: False while the shim is of a release before
// RestartSafeShim, whose Pods' VMs a restart of the node agent ends.
func (w *Window) ShimCurrent() (corev1.ConditionStatus, string, string) {
	w.mu.Lock()
	shim := w.shim
	w.mu.Unlock()
	if shim == "" {
		return corev1.ConditionUnknown, ReasonReleaseWindowUnstated, "the shim's release is not known or not stamped: no shim has called Info since the node agent's records began, or the shim was built from a checkout"
	}
	p, err := release.Parse(shim)
	if err != nil {
		return corev1.ConditionUnknown, ReasonReleaseWindowUnstated, fmt.Sprintf("the shim's release is not read: %v", err)
	}
	safe, _ := release.Parse(RestartSafeShim)
	if release.Compare(p, safe) < 0 {
		return corev1.ConditionFalse, ReasonShimBehind, fmt.Sprintf("the shim is of %s, before %s: a restart of the node agent, as every rollout of mica-node is, has containerd take each Pod of the node for ended and stop its VM once the node agent is back; upgrade the shim's system extension on the node to %s or later (ADR 0197, ADR 0201)", shim, RestartSafeShim, RestartSafeShim)
	}
	return corev1.ConditionTrue, ReasonShimCurrent, fmt.Sprintf("the shim is of %s, %s or later: it waits through a restart of the node agent", shim, RestartSafeShim)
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
	return fmt.Errorf("the node agent of %s is outside the release window of mica-controller of %s: %v; a new container is refused until the node agent is upgraded (ADR 0188)", w.self, w.controller, w.controllerErr)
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

// WarningRecorder records a Kubernetes Event of type Warning on a Node.
type WarningRecorder interface {
	RecordNodeWarning(ctx context.Context, node, reason, message string) error
}

// WindowReporter reads the controller's release from the RuntimeClasses of
// the node's handlers at start and every interval after, and writes the
// window on the Node.
type WindowReporter struct {
	window   *Window
	classes  ControllerReleaseReader
	nodes    WindowNodeWriter
	events   WarningRecorder
	node     string
	handlers []string
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time
	last     corev1.NodeCondition
	lastShim corev1.NodeCondition
}

// NewWindowReporter answers the reporter of window on the Node named node,
// whose handlers' RuntimeClasses carry the controller's release, recording a
// Warning Event on it through events when its shim is found to end VMs at a
// restart; an interval of 0 is DefaultWindowInterval.
func NewWindowReporter(window *Window, classes ControllerReleaseReader, nodes WindowNodeWriter, events WarningRecorder, node string, handlers []string, interval time.Duration, log *slog.Logger) *WindowReporter {
	if interval == 0 {
		interval = DefaultWindowInterval
	}
	return &WindowReporter{window: window, classes: classes, nodes: nodes, events: events, node: node, handlers: handlers, interval: interval, log: log, now: time.Now}
}

// Run reports until ctx ends, at each interval and when a shim states its
// release.
func (r *WindowReporter) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		r.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.window.seen:
		}
	}
}

// reportShim writes ShimCurrentConditionType when it changed and, when it
// turned False, logs it and records a Warning Event on the Node.
func (r *WindowReporter) reportShim(ctx context.Context) {
	status, reason, message := r.window.ShimCurrent()
	cond, changed := r.condition(r.lastShim, ShimCurrentConditionType, status, reason, message)
	if !changed {
		return
	}
	if err := r.nodes.SetNodeCondition(ctx, r.node, cond); err != nil {
		r.log.Warn("write whether the shim outlasts a restart on the Node", "node", r.node, "error", err)
		return
	}
	if status == corev1.ConditionFalse && r.lastShim.Status != corev1.ConditionFalse {
		r.log.Warn(message, "node", r.node, "reason", reason)
		if r.events != nil {
			if err := r.events.RecordNodeWarning(ctx, r.node, reason, message); err != nil {
				r.log.Warn("record the shim's release on the Node", "node", r.node, "error", err)
			}
		}
	}
	r.lastShim = cond
}

// condition answers the condition of type t with status, reason and message,
// keeping last's transition time when the status is the same, and whether it
// differs from last.
func (r *WindowReporter) condition(last corev1.NodeCondition, t corev1.NodeConditionType, status corev1.ConditionStatus, reason, message string) (corev1.NodeCondition, bool) {
	if status == last.Status && reason == last.Reason && message == last.Message {
		return last, false
	}
	cond := corev1.NodeCondition{Type: t, Status: status, Reason: reason, Message: message, LastHeartbeatTime: metav1.NewTime(r.now()), LastTransitionTime: metav1.NewTime(r.now())}
	if status == last.Status && !last.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = last.LastTransitionTime
	}
	return cond, true
}

// pass writes whether the shim outlasts a restart, then reads the
// controller's release, the first of the handlers' RuntimeClasses that names
// one, records it and writes the window's condition when it changed.
func (r *WindowReporter) pass(ctx context.Context) {
	r.reportShim(ctx)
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
	cond, changed := r.condition(r.last, WindowConditionType, status, reason, message)
	if !changed {
		return
	}
	if status == corev1.ConditionFalse {
		r.log.Warn(message, "node", r.node, "reason", reason)
	}
	if err := r.nodes.SetNodeCondition(ctx, r.node, cond); err != nil {
		r.log.Warn("write the release window on the Node", "node", r.node, "error", err)
		return
	}
	r.last = cond
}

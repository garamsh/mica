package nodecheck

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultInterval is how often the reporter checks the node again after
// its first check at start: containerd's version and runtime handlers change
// when its package is installed and containerd restarted, which needs no
// restart of the node agent.
const DefaultInterval = 5 * time.Minute

// NodeState is what the reporter reads of the Node: the runtime the kubelet
// reports and the condition as last written, nil when it has none.
type NodeState struct {
	Runtime   Runtime
	Condition *corev1.NodeCondition
}

// NodeStatusWriter reads a Node and writes one condition on its status,
// leaving the others.
type NodeStatusWriter interface {
	NodeState(ctx context.Context, name, conditionType string) (NodeState, error)
	SetNodeCondition(ctx context.Context, name string, condition corev1.NodeCondition) error
}

// Reporter checks the node at start and every interval after, and writes the
// result on the Node as ConditionType.
type Reporter struct {
	host     Host
	api      NodeStatusWriter
	node     string
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time
	// last is the message last logged, so an unchanged result is not logged
	// again.
	last string
}

// NewReporter answers a reporter for the Node named node; an interval of 0
// is DefaultInterval.
func NewReporter(host Host, api NodeStatusWriter, node string, interval time.Duration, log *slog.Logger) *Reporter {
	if interval == 0 {
		interval = DefaultInterval
	}
	return &Reporter{host: host, api: api, node: node, interval: interval, log: log, now: time.Now}
}

// Run checks and writes until ctx ends; a round that fails is logged and
// tried again at the next.
func (r *Reporter) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		if err := r.Round(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("the node's requirements are not written on the Node", "node", r.node, "condition", ConditionType, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Round reads the Node, checks the node, and writes the condition: its
// heartbeat each round, and its transition time when its status changes.
func (r *Reporter) Round(ctx context.Context) error {
	state, err := r.api.NodeState(ctx, r.node, ConditionType)
	if err != nil {
		return fmt.Errorf("read the Node %s: %w", r.node, err)
	}
	report := Check(r.host, &state.Runtime)
	status, reason, message := report.Condition()
	if message != r.last {
		r.last = message
		if report.Met() {
			r.log.Info("the node meets micad's requirements", "node", r.node, "virtualization", report.Virtualization)
		} else {
			for _, res := range report.Results {
				if !res.Met() {
					r.log.Warn("the node does not meet a requirement of micad", "node", r.node, "requirement", res.Requirement, "missing", res.Missing)
				}
			}
		}
	}
	now := metav1.NewTime(r.now().UTC().Truncate(time.Second))
	cond := corev1.NodeCondition{
		Type:               ConditionType,
		Status:             corev1.ConditionStatus(status),
		Reason:             reason,
		Message:            message,
		LastHeartbeatTime:  now,
		LastTransitionTime: now,
	}
	if old := state.Condition; old != nil && old.Status == cond.Status && !old.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = old.LastTransitionTime
	}
	if err := r.api.SetNodeCondition(ctx, r.node, cond); err != nil {
		return fmt.Errorf("write the condition on the Node %s: %w", r.node, err)
	}
	return nil
}

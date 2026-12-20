package node

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// LeaseWriter renews a coordination.k8s.io Lease of the node agent's
// namespace, creating it when it does not exist.
type LeaseWriter interface {
	RenewLease(ctx context.Context, name, holder string, duration time.Duration) error
}

// NodeLease is the node's Lease, named by the node and held by the node
// agent's Pod, which the node agent renews every period (ADR 0195). Its last
// renewal the API server accepted is the Reach the Fencer renews by.
type NodeLease struct {
	writer   LeaseWriter
	name     string
	holder   string
	duration time.Duration
	period   time.Duration
	retry    time.Duration
	log      *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	reached time.Time
	failing bool
}

// NewNodeLease answers the Lease of the name, held by holder for the fencing
// deadline's length at each renewal and renewed as often as the deadline is:
// every renewal period, and after a failure every retry.
func NewNodeLease(writer LeaseWriter, name, holder string, length time.Duration, log *slog.Logger) *NodeLease {
	period := length / deadlineRenewals
	return &NodeLease{writer: writer, name: name, holder: holder, duration: length, period: period, retry: min(deadlineRetry, period), log: log, now: time.Now}
}

// Reached answers the start of the last renewal the API server accepted, zero
// before the first: the API server was reached no earlier than that.
func (l *NodeLease) Reached() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reached
}

// Renew renews the Lease once and records the outcome.
func (l *NodeLease) Renew(ctx context.Context) error {
	start := l.now()
	ctx, cancel := context.WithTimeout(ctx, l.period)
	defer cancel()
	err := l.writer.RenewLease(ctx, l.name, l.holder, l.duration)
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case err != nil && !l.failing:
		l.log.Warn("renew the node's Lease", "lease", l.name, "error", err)
	case err == nil && l.failing:
		l.log.Info("renewed the node's Lease again", "lease", l.name)
	}
	l.failing = err != nil
	if err == nil {
		l.reached = start
	}
	return err
}

// Run renews the Lease every period, or every retry after a failure, until
// ctx ends.
func (l *NodeLease) Run(ctx context.Context) {
	for {
		wait := l.period
		l.mu.Lock()
		if l.failing {
			wait = l.retry
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		_ = l.Renew(ctx)
	}
}

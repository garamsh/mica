// Package sandboxlimit holds the cluster's limit on the number of Sandboxes, which the operator
// sets (ADR 0118 Consequences, ADR 0120 item 2). The limit is checked against a count taken
// before the create is allowed, so Sandboxes created at the same moment can each see the count
// under the limit and together pass it by as many as came at once.
package sandboxlimit

import (
	"context"
	"fmt"
)

// ReachedError is the refusal of a create when the cluster already holds Max Sandboxes or more.
type ReachedError struct {
	Count int
	Max   int
}

func (e *ReachedError) Error() string {
	return fmt.Sprintf("the cluster holds %d Sandboxes and its limit is %d", e.Count, e.Max)
}

// Limit allows a Sandbox's create while the cluster holds fewer than its maximum.
type Limit struct {
	max     int
	counter Counter
}

// New returns a Limit of max Sandboxes, counted by counter. A max of 0 is no limit, and counter
// is then never called.
func New(max int, counter Counter) Limit {
	return Limit{max: max, counter: counter}
}

// Max returns the limit, 0 for none.
func (l Limit) Max() int {
	return l.max
}

// AllowCreate returns nil when one more Sandbox may be created, a *ReachedError when the cluster
// already holds the maximum or more, and the counter's error, wrapped, when it could not count.
func (l Limit) AllowCreate(ctx context.Context) error {
	if l.max == 0 {
		return nil
	}
	count, err := l.counter.CountSandboxes(ctx)
	if err != nil {
		return fmt.Errorf("count sandboxes: %w", err)
	}
	if count >= l.max {
		return &ReachedError{Count: count, Max: l.max}
	}
	return nil
}

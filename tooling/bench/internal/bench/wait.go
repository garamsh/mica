package bench

import (
	"context"
	"fmt"
	"time"
)

// The waits of the Sandbox backend: a condition is polled every retryWait, or watchWait for one the
// API server reports, until it holds or waitCap passes, the cap a scenario waits for at most.
const (
	retryWait = 50 * time.Millisecond
	watchWait = 250 * time.Millisecond
	waitCap   = 120 * time.Second
)

// until calls cond every interval until it reports done, until ctx ends or limit passes. An error
// cond answers is a sign that the condition is not met yet, so it is retried, unless it is one no
// retry changes (permanent), which until returns at once. A ctx that ends returns its own error;
// when limit passes until returns an error saying it timed out, with the error cond answered last.
func until(ctx context.Context, interval, limit time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(limit)
	for {
		done, err := cond()
		if done {
			return nil
		}
		if permanent(err) {
			return err
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("timed out after %s: %w", limit, err)
			}
			return fmt.Errorf("timed out after %s", limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Package conformance is what the conformance suites of this module share: a scenario, and a way to
// run one that answers its failures instead of failing the test that runs it, for the broken fakes.
package conformance

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
)

// T is what a scenario needs of a test; *testing.T is one.
type T interface {
	Errorf(format string, args ...any)
	FailNow()
	Helper()
	Logf(format string, args ...any)
	Context() context.Context
	Cleanup(func())
}

// Recorder is a T that keeps what failed.
type Recorder struct {
	ctx      context.Context
	mu       sync.Mutex
	failures []string
	cleanups []func()
}

// Record runs f with a Recorder, its cleanups after it, and answers what failed.
func Record(ctx context.Context, f func(T)) []string {
	ctx, cancel := context.WithCancel(ctx)
	r := &Recorder{ctx: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.cleanup()
		defer cancel()
		f(r)
	}()
	<-done
	// What f started may go on and fail after it.
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.failures)
}

func (r *Recorder) cleanup() {
	r.mu.Lock()
	cleanups := r.cleanups
	r.mu.Unlock()
	for _, f := range slices.Backward(cleanups) {
		f()
	}
}

// Errorf implements T.
func (r *Recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

// FailNow implements T.
func (r *Recorder) FailNow() { runtime.Goexit() }

// Helper implements T.
func (r *Recorder) Helper() {}

// Logf implements T.
func (r *Recorder) Logf(string, ...any) {}

// Context implements T.
func (r *Recorder) Context() context.Context { return r.ctx }

// Cleanup implements T.
func (r *Recorder) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

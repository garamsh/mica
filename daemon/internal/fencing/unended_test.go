package fencing_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/fencing"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// unended are the ways a Machine "m" can have a VMM that does not end when the
// expiry passes.
var unended = map[string]func(*testing.T, *fenceEnv){
	"its VMM outlived its supervisor": func(t *testing.T, e *fenceEnv) {
		require.NoError(t, e.sup.Terminate(context.Background(), "m"))
		e.sup.FailAt("terminate:m", errBoom)
	},
	"its supervisor cannot be killed": func(_ *testing.T, e *fenceEnv) {
		e.sup.FailAt("terminate:m", errBoom)
	},
	"a Stop could not end it": func(t *testing.T, e *fenceEnv) {
		e.sup.FailAt("terminate:m", errBoom)
		require.Error(t, e.m.ForceStop(context.Background(), "m"))
		require.Equal(t, machine.StateFaulted, e.state(t, "m"))
	},
}

// newUnended is an env with the Machines "m" and "other" running for a minute
// more, "m" with a VMM that does not end.
func newUnended(t *testing.T, how func(*testing.T, *fenceEnv)) *fenceEnv {
	t.Helper()
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	for _, id := range []machine.MachineID{"m", "other"} {
		e.create(t, id, false, false)
		require.NoError(t, e.m.Start(ctx, id))
	}
	how(t, e)
	return e
}

// requireFenced requires that the expiry stopped the node, that "m" is started
// by nothing before its VMM is gone, also under a renewed deadline, and that the
// lifecycle ends it later.
func (e *fenceEnv) requireFenced(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	assert.Equal(t, fencing.PhaseExpired, e.status(t).Phase, "not everything has stopped")
	assert.Equal(t, machine.StateStopped, e.state(t, "other"))
	m, err := e.m.Inspect(ctx, "m")
	require.NoError(t, err)
	assert.Equal(t, machine.StateFaulted, m.State)
	assert.True(t, m.EndPending)

	e.renew(t, time.Hour, 2)
	requireKind(t, e.m.Start(ctx, "m"), machine.ErrPreconditionFailed)
	require.NoError(t, e.m.Start(ctx, "other"), "the node serves its other Machines")

	watching, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { defer close(watched); e.m.Watch(watching) }()
	defer func() { stop(); <-watched }()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, machine.StateFaulted, e.state(t, "m"))
	e.sup.Heal("terminate:m")
	require.Eventually(t, func() bool { return e.state(t, "m") == machine.StateStopped }, 5*time.Second, time.Millisecond)
	require.NoError(t, e.m.Start(ctx, "m"))
}

// A micad that starts after the expiry serves, however often it starts, with a
// VMM that does not end.
func TestReconcile_AVMMThatDoesNotEndIsNotFatal(t *testing.T) {
	for name, how := range unended {
		t.Run(name, func(t *testing.T) {
			e := newUnended(t, how)
			e.clock.Advance(time.Hour)
			e.restart(t)
			e.restart(t)
			e.requireFenced(t)
		})
	}
}

// Nor does a micad that serves end when the expiry passes.
func TestRun_AVMMThatDoesNotEndIsNotFatal(t *testing.T) {
	for name, how := range unended {
		t.Run(name, func(t *testing.T) {
			e := newUnended(t, how)
			ctx, stop := context.WithCancel(t.Context())
			ran := make(chan error, 1)
			go func() { ran <- e.svc.Run(ctx) }()

			e.clock.Advance(time.Hour)
			require.Eventually(t, func() bool {
				select {
				case err := <-ran:
					t.Fatalf("Run returned %v", err)
				default:
				}
				return e.state(t, "other") == machine.StateStopped && e.state(t, "m") == machine.StateFaulted
			}, 5*time.Second, time.Millisecond)
			e.requireFenced(t)

			stop()
			assert.ErrorIs(t, <-ran, context.Canceled, "Run served until its context ended")
		})
	}
}

// slowEnds are supervisors whose VMMs do not end within any caller's wait.
type slowEnds struct{ fencing.Supervisors }

func (slowEnds) Terminate(ctx context.Context, _ machine.MachineID) error {
	<-ctx.Done()
	return ctx.Err()
}

// A start waits once for all the VMMs that do not end, in Restore and Reconcile
// together, whatever their number.
func TestReconcile_WaitsOnceForAllThatDoNotEnd(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	ids := []machine.MachineID{"a", "b", "c", "d", "e", "f"}
	for i, id := range ids {
		e.create(t, id, false, false)
		require.NoError(t, e.m.Start(ctx, id))
		if i%2 == 0 {
			require.NoError(t, e.sup.Terminate(ctx, id), "half of them have lost their supervisors")
		}
	}
	e.clock.Advance(time.Hour)
	e.over = func(s fencing.Supervisors) fencing.Supervisors { return slowEnds{s} }

	const bound = 500 * time.Millisecond
	began := time.Now()
	e.restartBy(t, began.Add(bound))
	assert.Less(t, time.Since(began), 2*bound)
	for _, id := range ids {
		assert.Equal(t, machine.StateFaulted, e.state(t, id), id)
	}
}

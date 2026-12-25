package fencing_test

import (
	"context"
	"slices"
	"sync"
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

// expireNow has the expiry pass while micad serves, with the VMM of id not
// ending, and returns once the expiry has been carried out.
func (e *fenceEnv) expireNow(t *testing.T, id machine.MachineID) {
	t.Helper()
	e.sup.FailAt("terminate:"+string(id), errBoom)
	e.run(t)
	e.clock.Advance(time.Hour)
	require.Eventually(t, func() bool {
		return slices.Contains(e.events.Seen(), fencing.EventExpired)
	}, 5*time.Second, time.Millisecond)
}

// run serves the deadline until the test ends.
func (e *fenceEnv) run(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- e.svc.Run(ctx) }()
	t.Cleanup(func() { stop(); assert.ErrorIs(t, <-ran, context.Canceled) })
}

// requireStoppedOnceEnded requires that the deadline is expired, and not
// stopped, for as long as the VMM of id does not end.
func (e *fenceEnv) requireStoppedOnceEnded(t *testing.T, id machine.MachineID) {
	t.Helper()
	assert.Equal(t, fencing.PhaseExpired, e.status(t).Phase)
	calls := e.sup.Calls("terminate:" + string(id))
	require.Eventually(t, func() bool { return e.sup.Calls("terminate:"+string(id)) > calls }, 5*time.Second, time.Millisecond, "it is tried again")
	assert.Equal(t, fencing.PhaseExpired, e.status(t).Phase)
	e.sup.Heal("terminate:" + string(id))
	require.Eventually(t, func() bool { return e.status(t).Phase == fencing.PhaseStopped }, 5*time.Second, time.Millisecond)
}

// The deadline answers for the VMMs and not for the records: a call that holds
// the Machine keeps it from being marked, and from nothing else.
func TestInspect_IsExpiredWhileACallHoldsTheMachineOfAVMMThatDoesNotEnd(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	e.create(t, "m", false, false)
	require.NoError(t, e.m.Start(ctx, "m"))
	pausing, release := e.driver.Hold("pause")
	release = sync.OnceFunc(release)
	defer release()
	paused := make(chan error, 1)
	go func() { paused <- e.m.Pause(ctx, "m") }()
	<-pausing

	e.expireNow(t, "m")
	require.Equal(t, machine.StateRunning, e.state(t, "m"), "the setup: the call keeps the Machine from being marked")
	e.requireStoppedOnceEnded(t, "m")

	// And the Machine is settled once the call lets it go.
	release()
	<-paused
	require.Eventually(t, func() bool { return e.state(t, "m") == machine.StateStopped }, 5*time.Second, time.Millisecond)
}

func TestInspect_IsExpiredWhileTheVMMOfARunningRestoreDoesNotEnd(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	e.create(t, "m", false, false)
	require.NoError(t, e.m.Start(ctx, "m"))
	require.NoError(t, e.m.Pause(ctx, "m"))
	require.NoError(t, e.m.Snapshot(ctx, "m", "s", "r-s"))
	require.NoError(t, e.m.Stop(ctx, "m", 0))
	resuming, release := e.driver.Hold("resume")
	restored := make(chan error, 1)
	go func() { restored <- e.m.RestoreSnapshot(ctx, "q", "r-q", "s", machine.NetworkPolicy{}) }()
	select {
	case <-resuming:
	case err := <-restored:
		require.FailNow(t, "the restore ended before the resume", err)
	}
	defer func() { release(); <-restored }()

	e.expireNow(t, "q")
	_, err := e.m.Inspect(ctx, "q")
	require.ErrorIs(t, err, machine.ErrNotFound, "the setup: no Machine is listed")
	e.requireStoppedOnceEnded(t, "q")
}

// A record that cannot be read is never marked, over any number of starts.
func TestInspect_IsExpiredAfterARestartWhileAVMMDoesNotEnd(t *testing.T) {
	ctx := context.Background()
	for name, unreadable := range map[string]bool{"a record": false, "a record that cannot be read": true} {
		t.Run(name, func(t *testing.T) {
			e := newFenceEnv(t)
			e.renew(t, time.Minute, 1)
			e.create(t, "m", false, false)
			require.NoError(t, e.m.Start(ctx, "m"))
			if unreadable {
				require.NoError(t, e.states.Save(ctx, machine.Record{ID: "m", Unreadable: "torn"}))
			}
			e.sup.FailAt("terminate:m", errBoom)
			e.clock.Advance(time.Hour)
			for range 2 {
				e.restart(t)
				assert.Equal(t, fencing.PhaseExpired, e.status(t).Phase)
			}
			e.run(t)
			e.requireStoppedOnceEnded(t, "m")
		})
	}
}

// What an expiry left is not gone on with once a renewal has armed the deadline,
// so a VMM started since runs on.
func TestRun_DoesNotEndAVMMStartedAfterARenewal(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	e.create(t, "m", false, false)
	require.NoError(t, e.m.Start(ctx, "m"))
	e.expireNow(t, "m")
	require.Eventually(t, func() bool { return e.state(t, "m") == machine.StateFaulted }, 5*time.Second, time.Millisecond)

	e.renew(t, 24*time.Hour, 2)
	e.sup.Heal("terminate:m")
	require.NoError(t, e.m.Stop(ctx, "m", 0))
	require.NoError(t, e.m.Start(ctx, "m"))
	calls := e.sup.Calls("terminate:m")
	time.Sleep(1500 * time.Millisecond) // More than one pass over what an expiry left.
	assert.Equal(t, calls, e.sup.Calls("terminate:m"))
	assert.Equal(t, fencing.PhaseArmed, e.status(t).Phase)
	assert.Equal(t, machine.StateRunning, e.state(t, "m"))
}

// A renewal that comes before the Machine of a VMM the expiry ended is settled
// does not make the end the VMM's own (ADR 0033).
func TestWatch_AVMMTheExpiryEndedIsNotOneThatEndedOnItsOwnAfterARenewal(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Minute, 1)
	e.create(t, "m", false, false)
	require.NoError(t, e.m.Start(ctx, "m"))
	pausing, release := e.driver.Hold("pause")
	paused := make(chan error, 1)
	go func() { paused <- e.m.Pause(ctx, "m") }()
	<-pausing
	e.clock.Advance(time.Hour)
	require.NoError(t, e.svc.Reconcile(ctx, e.m, time.Now().Add(time.Second)))
	require.Equal(t, fencing.PhaseStopped, e.status(t).Phase)
	e.renew(t, time.Hour, 2)
	release()
	<-paused

	e.watch(t)
	stopped := func() bool { return e.state(t, "m") == machine.StateStopped }
	require.Eventually(t, stopped, 5*time.Second, time.Millisecond)
	assert.Equal(t, "the fencing expiry passed", e.inspect(t, "m").FailureReason)

	// The control: a VMM started since that ends by itself is told as one.
	require.NoError(t, e.m.Start(ctx, "m"))
	require.NoError(t, e.sup.Terminate(ctx, "m"))
	require.Eventually(t, stopped, 5*time.Second, time.Millisecond)
	assert.Contains(t, e.inspect(t, "m").FailureReason, "the VMM ended with no call asking it to")
}

// An expiry that comes to its Machines only after a renewal ends no VMM that may
// run again.
func TestExpire_DoesNotEndAVMMARenewalPermits(t *testing.T) {
	ctx := context.Background()
	e := newFenceEnv(t)
	e.renew(t, time.Hour, 1)
	e.create(t, "m", false, false)
	require.NoError(t, e.m.Start(ctx, "m"))

	assert.True(t, e.m.Expire(ctx, "m", time.Now().Add(time.Second)))
	assert.Equal(t, machine.StateRunning, e.state(t, "m"))
	e.expiry(t, "m") // Its supervisor lives.

	// The control: with the deadline expired, the same call ends it.
	e.clock.Advance(2 * time.Hour)
	assert.True(t, e.m.Expire(ctx, "m", time.Now().Add(time.Second)))
	assert.Equal(t, machine.StateStopped, e.state(t, "m"))
}

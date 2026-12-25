package machine_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

// outlived ends the Machine's supervisor and leaves its VMM, which no Terminate
// ends before the port heals.
func (e *env) outlived(t *testing.T, id machine.MachineID) {
	t.Helper()
	require.NoError(t, e.sup.Terminate(context.Background(), id))
	e.sup.FailAt("terminate", errBoom)
}

// requireHeld requires the Machine to be Faulted, waiting for its VMM's end and
// holding what the VMM may use.
func (e *env) requireHeld(t *testing.T, id machine.MachineID) machine.Machine {
	t.Helper()
	m := e.requireState(t, id, machine.StateFaulted)
	assert.True(t, m.EndPending)
	assert.Contains(t, m.FailureReason, errBoom.Error())
	_, tap := e.net.Applied(id)
	assert.True(t, tap, "the tap stays while the VMM does")
	_, disk := e.disks.Holds(machine.RootDiskID(id))
	assert.True(t, disk, "the root disk stays while the VMM does")
	return m
}

// requireEndedLater heals the port and requires a pass of Watch to stop the
// Machine and to take its tap.
func (e *env) requireEndedLater(t *testing.T, id machine.MachineID) {
	t.Helper()
	e.sup.Heal("terminate")
	machine.EndPending(context.Background(), e.svc)
	m := e.requireState(t, id, machine.StateStopped)
	assert.False(t, m.EndPending)
	assert.NotContains(t, m.FailureReason, "not gone yet")
	_, tap := e.net.Applied(id)
	assert.False(t, tap)
}

func TestVMMEnd_AVMMThatOutlivesItsSupervisorKeepsWhatItHolds(t *testing.T) {
	for _, state := range []machine.State{machine.StateRunning, machine.StatePaused} {
		t.Run(state.String(), func(t *testing.T) {
			e := newEnv(hotplugAndResize...)
			e.inState(t, "m", state)
			e.outlived(t, "m")

			machine.ObserveEnds(context.Background(), e.svc)

			assert.Contains(t, e.requireHeld(t, "m").FailureReason, endedOnItsOwn)
			e.requireStored(t, "m", machine.StateFaulted)
			e.requireEndedLater(t, "m")
		})
	}
}

func TestRestore_AVMMThatOutlivesItsSupervisorKeepsWhatItHolds(t *testing.T) {
	for _, state := range []machine.State{machine.StateRunning, machine.StatePaused} {
		t.Run(state.String(), func(t *testing.T) {
			e := newEnv(hotplugAndResize...)
			e.inState(t, "m", state)
			e.outlived(t, "m")

			e.svc = e.reopened(t)

			e.requireHeld(t, "m")
			e.requireEndedLater(t, "m")
		})
	}
}

// A micad that ends during a start leaves a record that is not Running, and a VMM
// that uses the Machine's tap and disks.
func TestRestore_AVMMOfAStartCutShortKeepsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	for _, state := range []machine.State{machine.StateCreated, machine.StateStopped} {
		t.Run(state.String(), func(t *testing.T) {
			e, boot := restartEnv()
			e.createdRestarting(t, "m", true)
			if state == machine.StateStopped {
				require.NoError(t, e.svc.Start(ctx, "m"))
				require.NoError(t, e.svc.Stop(ctx, "m", 0))
			}
			started, release := e.driver.Hold("boot")
			ended := make(chan error, 1)
			go func() { ended <- e.svc.Start(ctx, "m") }()
			<-started
			rec, _ := e.store.Record("m")
			require.Equal(t, state, rec.Machine.State)
			e.outlived(t, "m")

			svc := e.reopenedWith(t, machine.WithBootIdentity(boot))
			release()
			<-ended

			e.svc = svc
			e.requireHeld(t, "m")
			e.requireEndedLater(t, "m")
			require.NoError(t, e.svc.Start(ctx, "m"))
		})
	}
}

// A start that fails after its VMM was launched, and cannot end it, leaves a VMM
// that uses the Machine's tap and disks.
func TestStart_AVMMAFailedStartLeavesKeepsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "m", machine.StateCreated)
	e.sup.FailAt("start", errBoom)
	e.sup.FailAt("terminate", errBoom)

	requireKind(t, e.svc.Start(ctx, "m"), machine.ErrFailed)

	e.requireHeld(t, "m")
	e.sup.Heal("start")
	e.requireEndedLater(t, "m")
	require.NoError(t, e.svc.Start(ctx, "m"))
}

func TestRestoreSnapshot_AVMMAFailedStartLeavesKeepsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	e := newEnv(snapshotCaps...)
	e.snapshotted(t, "src", machine.StateRunning)
	e.sup.FailAt("start", errBoom)
	e.sup.FailAt("terminate", errBoom)

	requireKind(t, e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy), machine.ErrFailed)

	e.requireHeld(t, "new")
	e.sup.Heal("terminate")
	machine.EndPending(ctx, e.svc)
	e.requireNoMachine(t, "new")
	_, disk := e.disks.Holds("new-root")
	assert.False(t, disk)
}

// A Delete releases nothing before the VMM's end, whatever the state says.
func TestDelete_AStoppedMachineWhoseVMMDoesNotEndKeepsItsDisks(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "m", machine.StateStopped)
	e.sup.FailAt("terminate", errBoom)

	requireKind(t, e.svc.Delete(ctx, "m"), machine.ErrFailed)

	m := e.requireState(t, "m", machine.StateFaulted)
	assert.True(t, m.EndPending)
	_, disk := e.disks.Holds(machine.RootDiskID("m"))
	assert.True(t, disk)

	e.sup.Heal("terminate")
	require.NoError(t, e.svc.Delete(ctx, "m"))
	_, disk = e.disks.Holds(machine.RootDiskID("m"))
	assert.False(t, disk)
}

// slowEnds are supervisors whose VMMs take a moment to end, and that of stuck
// does not within any caller's wait.
type slowEnds struct {
	machine.Supervision
	stuck machine.MachineID
}

func (s slowEnds) Terminate(ctx context.Context, id machine.MachineID) error {
	takes := time.After(50 * time.Millisecond)
	if live, err := s.Live(ctx); err != nil || !slices.Contains(live, id) && id != s.stuck {
		return err
	}
	if id == s.stuck {
		takes = nil
	}
	select {
	case <-takes:
		return s.Supervision.Terminate(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// One VMM that is stuck does not use up the time of the others at a start.
func TestRestore_AStuckVMMLeavesTheOthersTheTimeToEnd(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "a", machine.StateRunning)
	require.NoError(t, e.sup.Terminate(ctx, "a"))
	for _, id := range []machine.MachineID{"b", "c"} {
		// The supervisor of a start that micad's end cut short.
		e.inState(t, id, machine.StateCreated)
		require.NoError(t, e.sup.Start(ctx, id, machine.ProcessDescription{}, machine.User{}))
	}

	svc := machine.NewService(e.driver, slowEnds{e.sup, "a"}, e.net, e.disks, e.images, e.snaps, e.guest, e.clock, e.store, e.permit, machine.NewUIDs(machine.UIDRange{First: 1000, Count: 256}), e.events, machine.WithKernels(memory.Kernels()))
	require.NoError(t, svc.Restore(ctx, time.Now().Add(500*time.Millisecond)))

	assert.Equal(t, machine.StateFaulted, inspected(t, svc, "a").State)
	assert.Equal(t, machine.StateCreated, inspected(t, svc, "b").State)
	assert.Equal(t, machine.StateCreated, inspected(t, svc, "c").State)
}

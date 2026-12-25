package machine_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// asleep is a Machine "p" of the spec that was paused, snapshotted as "s" and
// stopped.
func (e *env) asleep(t *testing.T, spec machine.Spec) {
	t.Helper()
	ctx := context.Background()
	e.podRunning(t, "p", spec)
	require.NoError(t, e.svc.Pause(ctx, "p"))
	require.NoError(t, e.svc.Snapshot(ctx, "p", "s", "snap"))
	require.NoError(t, e.svc.Stop(ctx, "p", 0))
}

func (e *env) restore(id machine.MachineID) error {
	return e.svc.RestoreSnapshot(context.Background(), id, request(id), "s", machine.NetworkPolicy{})
}

// A micad that ends during a restore leaves a VMM, with a claim locked, and a
// root disk under the Machine's name. The next start ends the one, unlike an
// orphan, and removes the other, so the restore can be repeated under the same
// identifier, as the node agent does.
func TestRestoreSnapshot_OneCutShortIsRepeatedAfterTheNextStart(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		hold func(*env) (<-chan struct{}, func())
		disk bool
		runs bool
	}{
		"before its root disk":     {hold: func(e *env) (<-chan struct{}, func()) { return e.disks.Hold("create-root-from") }},
		"once it has a root disk":  {hold: func(e *env) (<-chan struct{}, func()) { return e.net.Hold("apply") }, disk: true},
		"once its VMM has started": {hold: func(e *env) (<-chan struct{}, func()) { return e.driver.Hold("resume") }, disk: true, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.asleep(t, podSpec())
			reached, release := tt.hold(e)
			ended := make(chan error, 1)
			go func() { ended <- e.restore("q") }()
			<-reached
			live, err := e.sup.Live(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.runs, slices.Contains(live, "q"), "the setup: whether the VMM runs")
			_, err = e.disks.Stat(ctx, "q-root")
			require.Equal(t, tt.disk, err == nil, "the setup: whether the disk is there: %v", err)

			next := e.reopened(t)
			live, err = e.sup.Live(ctx)
			require.NoError(t, err)
			assert.NotContains(t, live, machine.MachineID("q"))
			assert.Empty(t, next.Orphans(ctx))
			_, err = next.Inspect(ctx, "q")
			require.ErrorIs(t, err, machine.ErrNotFound)
			state, err := e.sup.ListState(ctx)
			require.NoError(t, err)
			assert.NotContains(t, state, machine.MachineID("q"))
			_, err = e.disks.Stat(ctx, "q-root")
			require.ErrorIs(t, err, machine.ErrDiskAbsent)
			_, err = e.disks.Stat(ctx, "p-root")
			require.NoError(t, err, "the disk of another Machine stays")
			rec, recorded := e.store.Record("q")
			require.True(t, recorded)
			assert.False(t, rec.Request.Interrupted, "what was settled is not settled again")
			release()
			<-ended
		})
	}
}

// restoreCutShort leaves the record and the root disk of a restore of the
// snapshot "s" as "q" that micad's end cut short.
func (e *env) restoreCutShort(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := e.disks.CreateRootFrom(ctx, machine.DiskOwner{ID: "q"}, "/snapshots/s/disk")
	require.NoError(t, err)
	require.NoError(t, e.store.Save(ctx, machine.Record{ID: "q", Request: machine.Request{
		ID: "cut", Snapshot: "s", Interrupted: true, Failure: &machine.Error{Kind: machine.ErrFailed, Reason: "micad ended"},
	}}))
}

func TestRestoreSnapshot_TheOneCutShortSucceedsUnderItsIdentifier(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.asleep(t, podSpec())
	e.restoreCutShort(t)
	e.svc = e.reopened(t)
	require.NoError(t, e.restore("q"))
	m, err := e.svc.Inspect(ctx, "q")
	require.NoError(t, err)
	assert.Equal(t, machine.StateRunning, m.State)
}

// The disk is removed only where it is surely that restore's and the snapshot
// still has what is on it.
func TestRestoreSnapshot_TheRootDiskOfOneCutShortIsKeptWhenInDoubt(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*testing.T, *env){
		"the snapshot is gone": func(t *testing.T, e *env) { require.NoError(t, e.snaps.Remove(ctx, "s")) },
		"another Machine names it": func(t *testing.T, e *env) {
			rec, ok := e.store.Record("p")
			require.True(t, ok)
			rec.Machine.Disks = append(rec.Machine.Disks, rw("q-root"))
			require.NoError(t, e.store.Save(ctx, rec))
		},
		"a record cannot be read": func(t *testing.T, e *env) {
			require.NoError(t, e.store.Save(ctx, machine.Record{ID: "r", Unreadable: "torn"}))
		},
		"Create disk made it since": func(t *testing.T, e *env) {
			require.NoError(t, e.disks.Remove(ctx, "q-root"))
			require.NoError(t, e.disks.Create(ctx, machine.DiskEntry{ID: "q-root", Request: "mine", SizeBytes: 1 << 20, Filesystem: machine.FilesystemExt4}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.asleep(t, podSpec())
			e.restoreCutShort(t)
			change(t, e)
			e.svc = e.reopened(t)
			_, err := e.disks.Stat(ctx, "q-root")
			require.NoError(t, err)
			rec, _ := e.store.Record("q")
			assert.True(t, rec.Request.Interrupted, "the next start looks again")
			require.ErrorIs(t, e.svc.Create(ctx, "q", "create", podSpec()), machine.ErrPreconditionFailed)
			_, err = e.disks.Stat(ctx, "q-root")
			require.NoError(t, err, "nor does a call remove it")
		})
	}
}

// A root disk that was there before the restore is not the restore's, so it is
// never recorded as one for a start to remove.
func TestRestoreSnapshot_IsRefusedBeforeItsRecordWhenItsRootDiskExists(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.asleep(t, podSpec())
	require.NoError(t, e.svc.CreateDisk(ctx, "q-root", "mine", 1<<20, machine.FilesystemExt4))
	require.ErrorIs(t, e.restore("q"), machine.ErrPreconditionFailed)
	_, recorded := e.store.Record("q")
	assert.False(t, recorded)
	_, err := e.disks.Stat(ctx, "q-root")
	require.NoError(t, err)
	require.NoError(t, e.svc.DeleteDisk(ctx, "q-root"), "and nothing holds it")
	require.NoError(t, e.restore("q"))
}

// A failed restore that could not remove its root disk leaves that to the next
// start, whether the failure is remembered or a refusal.
func TestRestoreSnapshot_ARootDiskItCouldNotRemoveIsRemovedAtTheNextStart(t *testing.T) {
	ctx := context.Background()
	for name, fail := range map[string]func(*env) func(){
		"a failure": func(e *env) func() { e.driver.FailAt("resume", errBoom); return func() { e.driver.Heal("resume") } },
		"a refusal": func(e *env) func() { e.net.FailAt("apply", errBoom); return func() { e.net.Heal("apply") } },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.asleep(t, podSpec())
			mend := fail(e)
			e.disks.FailAt("remove", errBoom)
			require.ErrorContains(t, e.restore("q"), "the root disk could not be removed")
			mend()
			e.disks.Heal("remove")
			_, err := e.disks.Stat(ctx, "q-root")
			require.NoError(t, err, "the setup: the disk is left")

			e.svc = e.reopened(t)
			_, err = e.disks.Stat(ctx, "q-root")
			require.ErrorIs(t, err, machine.ErrDiskAbsent)
			require.NoError(t, e.svc.RestoreSnapshot(ctx, "q", "again", "s", machine.NetworkPolicy{}))
		})
	}
}

// The failed attempts a node forgets are not those whose disk a start is to
// remove.
func TestRestoreSnapshot_AnAttemptThatLeftItsRootDiskIsNotForgotten(t *testing.T) {
	e := newEnv(podCaps...)
	e.asleep(t, podSpec())
	e.svc = e.reopenedWith(t, machine.WithFailedAttemptsKept(1))
	e.driver.FailAt("resume", errBoom)
	e.disks.FailAt("remove", errBoom)
	require.Error(t, e.restore("q"))
	e.disks.Heal("remove")
	for _, id := range []machine.MachineID{"r1", "r2", "r3"} {
		require.Error(t, e.restore(id))
	}
	_, kept := e.store.Record("q")
	assert.True(t, kept)
	_, kept = e.store.Record("r1")
	assert.False(t, kept, "the control: a failed attempt is forgotten")
}

// leftRootDisk has a restore of "q" fail and leave its root disk.
func (e *env) leftRootDisk(t *testing.T) {
	t.Helper()
	e.driver.FailAt("resume", errBoom)
	e.disks.FailAt("remove", errBoom)
	require.ErrorContains(t, e.restore("q"), "the root disk could not be removed")
	e.driver.Heal("resume")
	e.disks.Heal("remove")
	_, err := e.disks.Stat(context.Background(), "q-root")
	require.NoError(t, err, "the setup: the disk is left")
}

// The next call for the identifier removes the disk, with no start between,
// and one that cannot leaves the mark for the one after it.
func TestRestoreSnapshot_ARootDiskItCouldNotRemoveIsRemovedByTheNextCall(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*env, machine.RequestID) error{
		"restore": func(e *env, r machine.RequestID) error {
			return e.svc.RestoreSnapshot(ctx, "q", r, "s", machine.NetworkPolicy{})
		},
		"create": func(e *env, r machine.RequestID) error { return e.svc.Create(ctx, "q", r, podSpec()) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.asleep(t, podSpec())
			e.leftRootDisk(t)
			e.sup.KeepState("q")
			e.disks.FailAt("remove", errBoom)
			e.net.FailAt("allocate", errBoom)
			require.ErrorIs(t, call(e, "second"), machine.ErrPreconditionFailed)
			rec, _ := e.store.Record("q")
			require.True(t, rec.Request.Interrupted, "the mark stays as long as the disk")
			assert.False(t, e.sup.HasState("q"), "the state of its VMM is removed")

			e.disks.Heal("remove")
			require.ErrorIs(t, call(e, "third"), machine.ErrFailed)
			_, err := e.disks.Stat(ctx, "q-root")
			require.ErrorIs(t, err, machine.ErrDiskAbsent, "an ordinary failure after it leaves no disk")

			e.net.Heal("allocate")
			require.NoError(t, call(e, "fourth"))
		})
	}
}

// A VMM that cannot be ended keeps its own identifier and claim from use, and
// not micad from its start. Its Machine is Faulted and holds the tap, the UID
// and the disks the VMM uses until Watch or a Delete has ended it, after which
// the restore can be repeated.
func TestRestoreSnapshot_AVMMOfOneCutShortThatCannotBeEndedKeepsWhatItHolds(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		spec    machine.Spec
		restore func(*env) error
	}{
		"no claim": {podSpec(), func(e *env) error { return e.restore("q") }},
		"a claim":  {claimSpec(), func(e *env) error { return e.restoreClaim("q", claimPath) }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.asleep(t, tt.spec)
			resuming, release := e.driver.Hold("resume")
			ended := make(chan error, 1)
			go func() { ended <- tt.restore(e) }()
			<-resuming

			e.sup.FailAt("terminate", errBoom)
			next := e.reopenedWith(t, machine.WithClaims(e.claims))
			_, running := e.sup.Running("q")
			require.True(t, running, "the setup: the VMM runs on")
			assert.True(t, e.sup.HasState("q"), "its state is not swept")
			_, err := e.disks.Stat(ctx, "q-root")
			require.NoError(t, err, "nor its disk removed")
			rec, _ := e.store.Record("q")
			assert.False(t, rec.Request.Interrupted, "the Machine is what the next start finds")
			e.svc = next
			uid := e.requireHeld(t, "q").User.UID
			again := func() error {
				return next.RestoreSnapshotRef(ctx, "q", "again", machine.SnapshotRef{ID: "s"}, machine.RestoreOptions{}, machine.NetworkPolicy{})
			}
			require.ErrorIs(t, again(), machine.ErrConflict)
			require.ErrorIs(t, next.Create(ctx, "q", "create", tt.spec), machine.ErrConflict)
			require.NoError(t, next.Create(ctx, "other", "other", podSpec()), "the node goes on")
			require.NoError(t, next.Start(ctx, "other"))

			other, err := next.Inspect(ctx, "other")
			require.NoError(t, err)
			assert.NotEqual(t, uid, other.User.UID)

			// The first process is only let go after its VMM has ended.
			e.sup.Heal("terminate")
			if name == "a claim" {
				require.NoError(t, next.Delete(ctx, "q"))
			} else {
				machine.EndPending(ctx, next)
			}
			e.requireNoMachine(t, "q")
			_, running = e.sup.Running("q")
			assert.False(t, running)
			assert.False(t, e.net.Allocated("q"))
			_, err = e.disks.Stat(ctx, "q-root")
			require.ErrorIs(t, err, machine.ErrDiskAbsent)
			require.NoError(t, next.Create(ctx, "q", "create", tt.spec))
			release()
			<-ended
		})
	}
}

// A VMM that outlives the kill of its supervisor is not seen by the next
// Terminate, which finds no supervisor. Its cgroup, which stays, tells of it.
func TestRestoreSnapshot_AVMMThatStillDiesKeepsTheRootDiskOfOneCutShort(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.asleep(t, podSpec())
	e.restoreCutShort(t)
	e.sup.KeepState("q")
	kept := func(when string) {
		_, err := e.disks.Stat(ctx, "q-root")
		require.NoError(t, err, when)
		rec, _ := e.store.Record("q")
		require.True(t, rec.Request.Interrupted, when)
	}

	e.sup.FailAt("terminate", errBoom)
	e.reopened(t)
	kept("a start whose Terminate times out")

	e.sup.Heal("terminate")
	e.sup.FailAt("remove-state", fmt.Errorf("the cgroup stays: %w", machine.ErrNotAttempted))
	next := e.reopened(t)
	kept("a start that finds no supervisor")
	require.ErrorIs(t, next.RestoreSnapshot(ctx, "q", "again", "s", machine.NetworkPolicy{}), machine.ErrPreconditionFailed)
	kept("a restore")
	require.ErrorIs(t, next.Create(ctx, "q", "create", podSpec()), machine.ErrPreconditionFailed)
	kept("a create")

	e.sup.Heal("remove-state")
	require.NoError(t, next.RestoreSnapshot(ctx, "q", "again", "s", machine.NetworkPolicy{}))
}

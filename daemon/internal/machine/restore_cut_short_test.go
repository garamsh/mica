package machine_test

import (
	"context"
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
			e.reopened(t)
			_, err := e.disks.Stat(ctx, "q-root")
			require.NoError(t, err)
			rec, _ := e.store.Record("q")
			assert.True(t, rec.Request.Interrupted, "the next start looks again")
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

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

// upgradeVMM replaces the daemon by one whose Driver is of version and holds
// the VMMs of restores, over the same records and snapshots, as an upgrade of
// the node does.
func (e *env) upgradeVMM(t *testing.T, version string, restores ...string) {
	t.Helper()
	info := e.driver.Info()
	info.Version, info.Restores = version, restores
	e.driver = memory.NewDriver(info)
	e.svc = e.reopenedWith(t)
}

// listed is the Machine id as List gives it.
func (e *env) listed(t *testing.T, id machine.MachineID) machine.Machine {
	t.Helper()
	list, err := e.svc.List(context.Background())
	require.NoError(t, err)
	i := slices.IndexFunc(list, func(m machine.Machine) bool { return m.ID == id })
	require.GreaterOrEqual(t, i, 0, "List gives Machine %s", id)
	return list[i]
}

// A VM goes on in the VMM it was started in through an upgrade of the daemon,
// so its snapshot is of that VMM and the upgraded node refuses to restore it
// (ADR 0211).
func TestSnapshot_RecordsTheVMMTheMachineRunsIn(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		id      machine.MachineID
		bringUp func(*testing.T, *env)
	}{
		{"started before the upgrade", "m", func(t *testing.T, e *env) { e.inState(t, "m", machine.StateRunning) }},
		{"restored before the upgrade", "r", func(t *testing.T, e *env) {
			e.snapshotted(t, "m", machine.StateRunning)
			require.NoError(t, e.svc.RestoreSnapshot(ctx, "r", "r-r", "snap", narrowPolicy))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(snapshotCaps...)
			tc.bringUp(t, e)
			e.upgradeVMM(t, "2")

			running := e.requireState(t, tc.id, machine.StateRunning)
			assert.Equal(t, "1", running.VMMVersion, "Inspect gives the VMM it runs in")
			assert.Equal(t, "2", running.Driver.Version, "beside the Driver in service")
			assert.Equal(t, "1", e.listed(t, tc.id).VMMVersion, "List gives it too")

			require.NoError(t, e.svc.Snapshot(ctx, tc.id, "old", "r-old"))
			taken, err := e.compatOf("old")
			require.NoError(t, err)
			assert.Equal(t, "1", taken.Version)
			err = e.svc.RestoreSnapshot(ctx, "new", "r-new", "old", narrowPolicy)
			requireKind(t, err, machine.ErrPreconditionFailed)
			assert.ErrorContains(t, err, "was made by inmem 1")

			require.NoError(t, e.svc.Stop(ctx, tc.id, time.Second))
			assert.Empty(t, e.requireState(t, tc.id, machine.StateStopped).VMMVersion, "a stopped Machine runs in none")
			assert.Empty(t, e.listed(t, tc.id).VMMVersion, "List says so too")
			require.NoError(t, e.svc.Start(ctx, tc.id))
			require.NoError(t, e.svc.Snapshot(ctx, tc.id, "booted", "r-booted"))
			taken, err = e.compatOf("booted")
			require.NoError(t, err)
			assert.Equal(t, "2", taken.Version, "a start runs the new VMM")
			require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-new2", "booted", narrowPolicy), "control: a VM of the new VMM is restored")
		})
	}
}

// An upgraded node that holds the VMM a snapshot was made by restores it in
// that VMM, which the Machine then records and its next snapshot with it
// (ADR 0234). One made by a version it does not hold is refused.
func TestRestore_RunsTheVMMThatMadeTheSnapshotWhereTheNodeHoldsIt(t *testing.T) {
	ctx := context.Background()
	e := newEnv(snapshotCaps...)
	e.snapshotted(t, "m", machine.StateRunning)

	e.upgradeVMM(t, "3", "2")
	err := e.svc.RestoreSnapshot(ctx, "refused", "r-refused", "snap", narrowPolicy)
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, "was made by inmem 1")
	assert.ErrorContains(t, err, "this node has inmem 3 or 2")

	e.upgradeVMM(t, "2", "1")
	require.NoError(t, e.svc.RestoreSnapshot(ctx, "r", "r-r", "snap", narrowPolicy))
	assert.Equal(t, "1", e.requireState(t, "r", machine.StateRunning).VMMVersion)
	require.NoError(t, e.svc.Snapshot(ctx, "r", "again", "r-again"))
	taken, err := e.compatOf("again")
	require.NoError(t, err)
	assert.Equal(t, "1", taken.Version)

	require.NoError(t, e.svc.Stop(ctx, "r", time.Second))
	require.NoError(t, e.svc.Start(ctx, "r"))
	assert.Equal(t, "2", e.requireState(t, "r", machine.StateRunning).VMMVersion, "a start runs the Driver's VMM")
}

// A record written before the version was kept is of the version every release
// before it shipped, whatever the Driver's is now.
func TestSnapshot_OfARecordWithoutAVMMVersionIsOfTheUnrecordedOne(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ driver, unrecorded string }{{"1", "1"}, {"2", "1"}} {
		t.Run("a Driver of "+tc.driver, func(t *testing.T) {
			e := newEnv(snapshotCaps...)
			e.inState(t, "m", machine.StateRunning)
			rec, ok := e.store.Record("m")
			require.True(t, ok)
			legacy := *rec.Machine
			require.Equal(t, "1", legacy.VMMVersion, "a start records it")
			legacy.VMMVersion = ""
			rec.Machine = &legacy
			require.NoError(t, e.store.Save(ctx, rec))
			info := e.driver.Info()
			info.UnrecordedVersion = tc.unrecorded
			e.driver = memory.NewDriver(info)
			e.upgradeVMM(t, tc.driver)

			assert.Equal(t, tc.unrecorded, e.requireState(t, "m", machine.StateRunning).VMMVersion)
			assert.Equal(t, tc.unrecorded, e.listed(t, "m").VMMVersion)
			require.NoError(t, e.svc.Snapshot(ctx, "m", "old", "r-old"))
			taken, err := e.compatOf("old")
			require.NoError(t, err)
			assert.Equal(t, tc.unrecorded, taken.Version)
			err = e.svc.RestoreSnapshot(ctx, "new", "r-new", "old", narrowPolicy)
			if tc.driver == tc.unrecorded {
				require.NoError(t, err)
			} else {
				requireKind(t, err, machine.ErrPreconditionFailed)
			}
		})
	}
}

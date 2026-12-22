package machine_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

// upgradeVMM replaces the daemon by one whose Driver is of version, over the
// same records and snapshots, as an upgrade of the node does.
func (e *env) upgradeVMM(t *testing.T, version string) {
	t.Helper()
	info := e.driver.Info()
	info.Version = version
	e.driver = memory.NewDriver(info)
	e.svc = e.reopenedWith(t)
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

			require.NoError(t, e.svc.Snapshot(ctx, tc.id, "old", "r-old"))
			taken, err := e.compatOf("old")
			require.NoError(t, err)
			assert.Equal(t, "1", taken.Version)
			err = e.svc.RestoreSnapshot(ctx, "new", "r-new", "old", narrowPolicy)
			requireKind(t, err, machine.ErrPreconditionFailed)
			assert.ErrorContains(t, err, "was made by inmem 1")

			require.NoError(t, e.svc.Stop(ctx, tc.id, time.Second))
			require.NoError(t, e.svc.Start(ctx, tc.id))
			require.NoError(t, e.svc.Snapshot(ctx, tc.id, "booted", "r-booted"))
			taken, err = e.compatOf("booted")
			require.NoError(t, err)
			assert.Equal(t, "2", taken.Version, "a start runs the new VMM")
			require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-new2", "booted", narrowPolicy), "control: a VM of the new VMM is restored")
		})
	}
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

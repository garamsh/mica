package machine_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

const (
	claimPath     = "/pods/one/data"
	claimCapacity = 10 << 30
)

// claimSpec is a Pod-form Machine of one claim volume.
func claimSpec() machine.Spec {
	spec := podSpec()
	spec.Pod.Volumes = []machine.Volume{{Name: "data", Medium: machine.VolumeClaim, HostPath: claimPath, SizeBytes: claimCapacity, FSGroup: 2000}}
	return spec
}

// suspended is a claim Machine "p" that was paused, snapshotted as "s" and stopped.
func (e *env) suspended(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	e.podRunning(t, "p", claimSpec())
	require.NoError(t, e.svc.Pause(ctx, "p"))
	require.NoError(t, e.svc.Snapshot(ctx, "p", "s", "snap"))
	require.NoError(t, e.svc.Stop(ctx, "p", 0))
}

func (e *env) restoreClaim(id machine.MachineID, path string) error {
	return e.svc.RestoreSnapshotRef(context.Background(), id, request(id), machine.SnapshotRef{ID: "s"}, machine.RestoreOptions{Claims: []machine.ClaimPath{{Volume: "data", HostPath: path}}}, machine.NetworkPolicy{})
}

// requireStale requires a refusal that names the claim volume, which is what
// tells a client to boot instead.
func requireStale(t *testing.T, err error, volume string) {
	t.Helper()
	require.ErrorIs(t, err, machine.ErrPreconditionFailed)
	var refusal *machine.Error
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, volume, refusal.StaleVolume)
}

func TestClaims_ABootGivesTheVMMTheDiskAfterTheRootDiskAndTheGuestItsUUID(t *testing.T) {
	e := newEnv(podCaps...)
	e.podRunning(t, "p", claimSpec())

	process, running := e.sup.Running("p")
	require.True(t, running)
	assert.Len(t, process.HeldFiles, 1, "the supervisor keeps the lock")
	spec := e.driver.BootedWith("p")
	require.Len(t, spec.Devices, 2)
	assert.Equal(t, claimPath+"/disk.img", spec.Devices[1].Path)
	assert.False(t, spec.Devices[1].ReadOnly)
	user, _ := e.sup.User("p")
	assert.Equal(t, user, e.claims.Given(claimPath), "the VMM's user can open the disk")
	assert.EqualValues(t, claimCapacity, e.claims.Capacity(claimPath))
	volume := e.guest.Boots("p")[0].Pod.Volumes[0]
	assert.Equal(t, machine.GuestVolume{Name: "data", Medium: machine.VolumeClaim, SizeBytes: claimCapacity, DiskUUID: e.claims.Mark(claimPath).Disk, FSGroup: 2000}, volume)
}

func TestClaims_ASecondVMIsRefusedWhileTheFirstRuns(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", claimSpec())
	require.NoError(t, e.svc.Create(ctx, "q", request("q"), claimSpec()))

	err := e.svc.Start(ctx, "q")
	require.ErrorIs(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, `claim volume "data"`)
	e.requireState(t, "q", machine.StateCreated)

	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	require.NoError(t, e.svc.Start(ctx, "q"), "the disk is free once the first VM ended")
}

func TestClaims_TwoCopiesOfOneDiskInAPodAreRefused(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	spec := claimSpec()
	spec.Pod.Volumes = append(spec.Pod.Volumes, machine.Volume{Name: "copy", Medium: machine.VolumeClaim, HostPath: "/pods/one/copy", SizeBytes: claimCapacity})
	require.NoError(t, e.svc.Create(ctx, "p", request("p"), spec))
	require.NoError(t, e.svc.Start(ctx, "p"), "two claims of their own disks start")
	require.NoError(t, e.svc.Stop(ctx, "p", 0))

	e.claims.Clone(claimPath, "/pods/one/copy")
	require.ErrorContains(t, e.svc.Start(ctx, "p"), "copies of one disk")
}

func TestClaims_AnAgentWithoutThemIsRefused(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.guest.SetAgent(machine.GuestAgent{Version: "old", Features: []string{machine.FeatureContainers}})
	require.NoError(t, e.svc.Create(ctx, "p", request("p"), claimSpec()))
	require.ErrorContains(t, e.svc.Start(ctx, "p"), machine.FeatureClaims)
	e.podRunning(t, "q", podSpec())
}

func TestClaims_TheGenerationIsRenewedBeforeTheVMRuns(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		step   string
		before func(*testing.T, *env)
		call   func(*env) error
	}{
		"start": {"boot", func(t *testing.T, e *env) {
			require.NoError(t, e.svc.Create(ctx, "p", request("p"), claimSpec()))
		}, func(e *env) error { return e.svc.Start(ctx, "p") }},
		"resume": {"resume", func(t *testing.T, e *env) {
			e.podRunning(t, "p", claimSpec())
			require.NoError(t, e.svc.Pause(ctx, "p"))
		}, func(e *env) error { return e.svc.Resume(ctx, "p") }},
		"restore": {"resume", func(t *testing.T, e *env) { e.suspended(t) }, func(e *env) error { return e.restoreClaim("q", claimPath) }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			tt.before(t, e)
			before := e.claims.Mark(claimPath).Generation
			entered, release := e.driver.Hold(tt.step)
			done := make(chan error, 1)
			go func() { done <- tt.call(e) }()
			<-entered
			assert.NotEqual(t, before, e.claims.Mark(claimPath).Generation)
			release()
			require.NoError(t, <-done)
		})
	}
}

func TestClaims_APauseWritesOutThenFreezesAndAResumeThaws(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", claimSpec())
	require.NoError(t, e.svc.Pause(ctx, "p"))
	assert.Equal(t, []string{"sync-claims", "freeze-claims"}, e.guest.ClaimSteps("p"))
	assert.True(t, e.guest.ClaimsFrozen("p"))
	require.NoError(t, e.svc.Resume(ctx, "p"))
	assert.False(t, e.guest.ClaimsFrozen("p"))
}

func TestClaims_APauseThatCannotWriteOutFailsAndLeavesTheVMRunning(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"sync-claims", "freeze-claims"} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.podRunning(t, "p", claimSpec())
			e.guest.FailAt(step, errBoom)
			require.ErrorIs(t, e.svc.Pause(ctx, "p"), machine.ErrFailed)
			e.requireState(t, "p", machine.StateRunning)
			assert.False(t, e.guest.ClaimsFrozen("p"))
			assert.Zero(t, e.driver.Calls("pause"), "the VM is not paused over data that is not written")
			assert.Equal(t, 3, e.guest.Calls(step))

			e.guest.Heal(step)
			require.NoError(t, e.svc.Pause(ctx, "p"))
		})
	}
}

// A pause whose caller gave up would leave the VM paused with nobody to resume
// it: the write-out ends with the caller, and a pause made meanwhile is undone.
func TestClaims_APauseNobodyWaitsForLeavesTheVMRunning(t *testing.T) {
	for _, step := range []string{"sync-claims", "freeze-claims"} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.podRunning(t, "p", claimSpec())
			ctx, giveUp := context.WithCancel(context.Background())
			e.guest.AtClaimStep(step, func(ctx context.Context) error {
				giveUp()
				if step == "sync-claims" {
					<-ctx.Done() // Data is written out until the call ends.
				}
				return ctx.Err()
			})
			require.ErrorIs(t, e.svc.Pause(ctx, "p"), machine.ErrFailed)
			e.requireState(t, "p", machine.StateRunning)
			assert.False(t, e.guest.ClaimsFrozen("p"))
			assert.Equal(t, e.driver.Calls("pause"), e.driver.Calls("resume"))
			assert.Equal(t, 1, e.guest.Calls("sync-claims"), "it is not tried again")

			e.guest.AtClaimStep(step, nil)
			require.NoError(t, e.svc.Pause(context.Background(), "p"))
		})
	}
}

// The guest thaws itself 10 seconds after it froze, so a pause confirmed late
// may be over a filesystem that was written again.
func TestClaims_APauseConfirmedLateIsUndoneAndTriedAgain(t *testing.T) {
	ctx := context.Background()
	now, slow := epoch, 0
	var e *env
	e = newEnvWith(podCaps, machine.PausingOn(func() time.Time {
		if e.driver.Calls("pause") > 0 && slow > 0 {
			slow--
			now = now.Add(6 * time.Second)
		}
		return now
	}))
	e.podRunning(t, "p", claimSpec())

	slow = 1
	require.NoError(t, e.svc.Pause(ctx, "p"), "the second attempt is in time")
	assert.Equal(t, 2, e.driver.Calls("pause"))
	assert.Equal(t, 1, e.driver.Calls("resume"))
	assert.True(t, e.guest.ClaimsFrozen("p"))
	require.NoError(t, e.svc.Resume(ctx, "p"))

	slow = 100
	require.ErrorContains(t, e.svc.Pause(ctx, "p"), "longer than")
	e.requireState(t, "p", machine.StateRunning)
	assert.False(t, e.guest.ClaimsFrozen("p"))
}

func TestClaims_ASnapshotNeedsTheMachinePausedAndRenewsTheGenerationItRecords(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", claimSpec())
	require.ErrorIs(t, e.svc.Snapshot(ctx, "p", "s", "snap"), machine.ErrPreconditionFailed)
	require.NoError(t, e.svc.Pause(ctx, "p"))
	paused := e.claims.Mark(claimPath)
	require.NoError(t, e.svc.Snapshot(ctx, "p", "s", "snap"))

	record, err := e.snaps.Record(ctx, "s")
	require.NoError(t, err)
	assert.Equal(t, []machine.SnapshotClaim{{Volume: "data", Mark: e.claims.Mark(claimPath)}}, record.Claims)
	assert.NotEqual(t, paused.Generation, record.Claims[0].Mark.Generation, "a copy of the claim from before the pause has another")
}

func TestClaims_ARestoreTakesTheClaimAtItsNewPath(t *testing.T) {
	e := newEnv(podCaps...)
	e.suspended(t)
	const moved = "/pods/two/data"
	e.claims.Move(claimPath, moved)
	require.NoError(t, e.restoreClaim("q", moved))
	require.NoError(t, e.restoreClaim("q", moved), "a repeat is the same restore")
	require.ErrorIs(t, e.restoreClaim("q", claimPath), machine.ErrConflict)

	m := e.requireState(t, "q", machine.StateRunning)
	assert.Equal(t, moved, m.Pod.Volumes[0].HostPath)
	spec := e.driver.RestoredWith("q")
	require.Len(t, spec.Devices, 2)
	assert.Equal(t, moved+"/disk.img", spec.Devices[1].Path)
	process, _ := e.sup.Running("q")
	assert.Len(t, process.HeldFiles, 1)
}

func TestClaims_ARestoreIsRefusedOnADiskThatIsNotTheSnapshots(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		change func(*testing.T, *env)
		volume string
		path   string
	}{
		"written by another VM": {change: func(t *testing.T, e *env) {
			e.podRunning(t, "other", claimSpec())
			require.NoError(t, e.svc.Stop(ctx, "other", 0))
		}},
		"restored once already": {change: func(t *testing.T, e *env) {
			require.NoError(t, e.restoreClaim("once", claimPath))
			require.NoError(t, e.svc.Stop(ctx, "once", 0))
		}},
		"a claim with no disk": {path: "/pods/two/new"},
		"another claim's disk at the same generation": {path: "/pods/two/used", change: func(t *testing.T, e *env) {
			spec := claimSpec()
			spec.Pod.Volumes[0].HostPath = "/pods/two/used"
			e.podRunning(t, "other", spec)
			require.NoError(t, e.svc.Stop(ctx, "other", 0))
			e.claims.SetMark("/pods/two/used", machine.ClaimMark{Disk: e.claims.Mark("/pods/two/used").Disk, Generation: e.claims.Mark(claimPath).Generation})
		}},
		"an unknown volume": {volume: "nosuch"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.suspended(t)
			if tt.change != nil {
				tt.change(t, e)
			}
			volume, path := "data", claimPath
			if tt.volume != "" {
				volume = tt.volume
			}
			if tt.path != "" {
				path = tt.path
			}
			err := e.svc.RestoreSnapshotRef(ctx, "q", request("q"), machine.SnapshotRef{ID: "s"}, machine.RestoreOptions{Claims: []machine.ClaimPath{{Volume: volume, HostPath: path}}}, machine.NetworkPolicy{})
			requireStale(t, err, volume)
			_, err = e.svc.Inspect(ctx, "q")
			require.ErrorIs(t, err, machine.ErrNotFound, "nothing is left of it")
			require.NoError(t, e.svc.Create(ctx, "q", request("q"), claimSpec()))
			require.NoError(t, e.svc.Start(ctx, "q"), "the Machine boots with the claim instead")
		})
	}
}

// A VM asleep on the node's disk is paused, snapshotted and ended, and its wake
// is a restore of the same Machine's claim.
func TestClaims_ARestoreIsRefusedWhileAnotherVMHasTheDisk(t *testing.T) {
	e := newEnv(podCaps...)
	e.suspended(t)
	e.podRunning(t, "other", claimSpec())
	require.ErrorIs(t, e.restoreClaim("q", claimPath), machine.ErrPreconditionFailed)
}

func TestClaims_ANodeWithoutThemRefusesThePod(t *testing.T) {
	e := newEnvWith(podCaps, machine.WithClaims(nil))
	require.ErrorIs(t, e.svc.Create(context.Background(), "p", request("p"), claimSpec()), machine.ErrUnsupported)
	require.NoError(t, e.svc.Create(context.Background(), "q", request("q"), podSpec()))
}

// A backup taken while the VM ran and put back after its suspend has the
// generation before the snapshot's, and one start on it draws the next.
func TestClaims_ABackupPutBackAndWrittenIsNotTheSnapshotsDisk(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", claimSpec())
	backup := e.claims.Mark(claimPath)
	require.NoError(t, e.svc.Pause(ctx, "p"))
	require.NoError(t, e.svc.Snapshot(ctx, "p", "s", "snap"))
	require.NoError(t, e.svc.Stop(ctx, "p", 0))

	e.claims.SetMark(claimPath, backup)
	requireStale(t, e.restoreClaim("untouched", claimPath), "data")
	e.podRunning(t, "other", claimSpec())
	require.NoError(t, e.svc.Stop(ctx, "other", 0))
	requireStale(t, e.restoreClaim("q", claimPath), "data")
}

// A micad that ends during a restore leaves a VMM that has the claim locked and
// a root disk under the Machine's name. The next start ends the one, unlike an
// orphan, and removes the other, so the restore can be repeated under the same
// identifier, as the node agent does.
func TestClaims_ARestoreCutShortIsRepeatedAfterTheNextStart(t *testing.T) {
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
			e.suspended(t)
			reached, release := tt.hold(e)
			ended := make(chan error, 1)
			go func() { ended <- e.restoreClaim("q", claimPath) }()
			<-reached
			live, err := e.sup.Live(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.runs, slices.Contains(live, "q"), "the setup: whether the VMM runs")
			_, err = e.disks.Stat(ctx, "q-root")
			require.Equal(t, tt.disk, err == nil, "the setup: whether the disk is there: %v", err)

			next := e.reopenedWith(t, machine.WithClaims(e.claims))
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

func TestClaims_TheRestoreCutShortSucceedsUnderItsIdentifier(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.suspended(t)
	e.restoreCutShort(t)
	e.svc = e.reopenedWith(t, machine.WithClaims(e.claims))
	require.NoError(t, e.restoreClaim("q", claimPath))
	m, err := e.svc.Inspect(ctx, "q")
	require.NoError(t, err)
	assert.Equal(t, machine.StateRunning, m.State)
}

// The disk is removed only where it is surely that restore's and the snapshot
// still has what is on it.
func TestClaims_TheRootDiskOfARestoreCutShortIsKeptWhenInDoubt(t *testing.T) {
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
			e.suspended(t)
			e.restoreCutShort(t)
			change(t, e)
			e.reopenedWith(t, machine.WithClaims(e.claims))
			_, err := e.disks.Stat(ctx, "q-root")
			require.NoError(t, err)
			rec, _ := e.store.Record("q")
			assert.True(t, rec.Request.Interrupted, "the next start looks again")
		})
	}
}

// A root disk that was there before the restore is not the restore's, so it is
// never recorded as one for a start to remove.
func TestClaims_ARestoreIsRefusedBeforeItsRecordWhenItsRootDiskExists(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.suspended(t)
	require.NoError(t, e.svc.CreateDisk(ctx, "q-root", "mine", 1<<20, machine.FilesystemExt4))
	require.ErrorIs(t, e.restoreClaim("q", claimPath), machine.ErrPreconditionFailed)
	_, recorded := e.store.Record("q")
	assert.False(t, recorded)
	_, err := e.disks.Stat(ctx, "q-root")
	require.NoError(t, err)
	require.NoError(t, e.svc.DeleteDisk(ctx, "q-root"), "and nothing holds it")
	require.NoError(t, e.restoreClaim("q", claimPath))
}

// A refused restore is not remembered, also when it had begun.
func TestClaims_ARestoreRefusedAfterItBeganIsForgotten(t *testing.T) {
	e := newEnv(podCaps...)
	e.suspended(t)
	e.net.FailAt("apply", errBoom)
	require.ErrorIs(t, e.restoreClaim("q", claimPath), machine.ErrPreconditionFailed)
	_, recorded := e.store.Record("q")
	assert.False(t, recorded)
	e.net.Heal("apply")
	require.NoError(t, e.restoreClaim("q", claimPath))
}

// A load that fails has run nothing, so the snapshot still restores; once the
// VM may have run, it does not.
func TestClaims_AFailedLoadLeavesTheSnapshotGood(t *testing.T) {
	for step, good := range map[string]bool{"restore": true, "resume": false} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.suspended(t)
			e.driver.FailAt(step, errBoom)
			require.ErrorIs(t, e.restoreClaim("q", claimPath), machine.ErrFailed)
			e.driver.Heal(step)
			if good {
				require.NoError(t, e.restoreClaim("again", claimPath))
				return
			}
			requireStale(t, e.restoreClaim("again", claimPath), "data")
		})
	}
}

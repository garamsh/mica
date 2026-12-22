package machine_test

import (
	"context"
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

// A micad that ends during a restore leaves a VMM that has the claim locked. The
// next start ends it, unlike an orphan, so the claim is free for the next Pod.
func TestClaims_ARestoreCutShortIsEndedAtTheNextStart(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.suspended(t)
	resuming, release := e.driver.Hold("resume")
	ended := make(chan error, 1)
	go func() { ended <- e.restoreClaim("q", claimPath) }()
	<-resuming
	live, err := e.sup.Live(ctx)
	require.NoError(t, err)
	require.Contains(t, live, machine.MachineID("q"), "the setup: the VMM runs")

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
	release()
	<-ended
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

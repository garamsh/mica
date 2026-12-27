package machine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

const sharedBytes = 64 << 20

func sharingEnv() (*env, *memory.SharedMemory) {
	shared := memory.NewSharedMemory()
	return newEnvWith(append([]machine.Capability{machine.CapabilitySnapshot}, hotplugAndResize...), machine.WithSharedMemory(shared)), shared
}

func (e *env) vmmShares(t *testing.T, id machine.MachineID) bool {
	t.Helper()
	has, err := e.driver.HasSharedMemory(context.Background(), id)
	require.NoError(t, err)
	return has
}

// opened is what a client is told of the Machine's memory, whose file it closes.
func (e *env) opened(t *testing.T, svc machine.Service, id machine.MachineID) machine.OpenedMemory {
	t.Helper()
	o, err := svc.OpenSharedMemory(context.Background(), id)
	require.NoError(t, err)
	require.NoError(t, o.File.Close())
	assert.NotEmpty(t, o.Run)
	assert.NotEmpty(t, o.ID)
	o.File = nil
	return o
}

func TestSharedMemory_IsNewAtEachStartAndFreedWhenTheVMMEnds(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "m", machine.StateCreated)
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	assert.Zero(t, shared.Size("m"), "a Machine with no VMM takes no memory")

	for run := 1; run <= 2; run++ {
		require.NoError(t, e.svc.Start(ctx, "m"))
		assert.Equal(t, "/shared-memory/m", e.driver.BootedWith("m").SharedDir)
		assert.True(t, e.vmmShares(t, "m"))
		assert.Equal(t, run, e.guest.Calls("find-shared-memory"))
		assert.EqualValues(t, sharedBytes, shared.Size("m"))
		assert.Equal(t, run, shared.Made())
		require.NoError(t, e.svc.Stop(ctx, "m", time.Second))
		assert.Zero(t, shared.Size("m"))
		assert.EqualValues(t, sharedBytes, e.requireState(t, "m", machine.StateStopped).SharedMemoryBytes)
	}

	require.NoError(t, e.svc.Start(ctx, "m"))
	require.NoError(t, e.sup.Terminate(ctx, "m"), "the VMM ends by itself")
	machine.ObserveEnds(ctx, e.svc)
	e.requireState(t, "m", machine.StateStopped)
	assert.Zero(t, shared.Size("m"), "freed also when no call ended the VMM")

	require.NoError(t, e.svc.Delete(ctx, "m"))
	ids, err := shared.List()
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestSharedMemory_AMachineWithNoneTakesNone(t *testing.T) {
	e, shared := sharingEnv()
	e.inState(t, "m", machine.StateRunning)
	assert.Zero(t, shared.Made())
	assert.False(t, e.vmmShares(t, "m"))
	assert.Zero(t, e.guest.Calls("find-shared-memory"))

	bare := newEnv(hotplugAndResize...)
	bare.inState(t, "m", machine.StateRunning)
	assert.Empty(t, bare.driver.BootedWith("m").SharedDir, "a node that shares no memory gives no directory")
	requireKind(t, bare.svc.AttachSharedMemory(context.Background(), "m", sharedBytes), machine.ErrUnsupported)
}

func TestAttachSharedMemory_ToARunningMachine(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "m", machine.StateRunning)
	_, err := e.svc.OpenSharedMemory(ctx, "m")
	requireKind(t, err, machine.ErrPreconditionFailed)
	requireKind(t, e.svc.AttachSharedMemory(ctx, "m", 0), machine.ErrInvalid)

	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes), "a repeat")
	assert.Equal(t, 1, shared.Made())
	assert.Equal(t, 1, e.driver.Calls("attach-shared-memory"))
	requireKind(t, e.svc.AttachSharedMemory(ctx, "m", 2*sharedBytes), machine.ErrPreconditionFailed)
	first := e.opened(t, e.svc, "m")
	assert.Equal(t, first, e.opened(t, e.svc, "m"), "the same memory")
	require.NoError(t, e.svc.Pause(ctx, "m"))
	_, err = e.svc.OpenSharedMemory(ctx, "m")
	requireKind(t, err, machine.ErrPreconditionFailed)
	require.NoError(t, e.svc.Resume(ctx, "m"))

	require.NoError(t, e.svc.DetachSharedMemory(ctx, "m"))
	require.NoError(t, e.svc.DetachSharedMemory(ctx, "m"), "a repeat")
	assert.Equal(t, 1, e.guest.Calls("release-shared-memory"))
	assert.False(t, e.vmmShares(t, "m"))
	assert.Zero(t, shared.Size("m"))
	assert.Zero(t, e.requireState(t, "m", machine.StateRunning).SharedMemoryBytes)

	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	second := e.opened(t, e.svc, "m")
	assert.Equal(t, first.Run, second.Run)
	assert.NotEqual(t, first.ID, second.ID, "the run is the same and the bytes are not")
	require.NoError(t, e.svc.Stop(ctx, "m", time.Second))
	require.NoError(t, e.svc.Start(ctx, "m"))
	third := e.opened(t, e.svc, "m")
	assert.NotEqual(t, second.Run, third.Run)
	assert.NotEqual(t, second.ID, third.ID)
}

// An agent that cannot release the device would keep it on the VMM.
func TestAttachSharedMemory_AsksAnOlderAgentBeforeTheVMM(t *testing.T) {
	e, shared := sharingEnv()
	e.guest.SetAgent(machine.GuestAgent{Version: "older", Features: []string{machine.FeaturePlugins}})
	e.inState(t, "m", machine.StateRunning)
	err := e.svc.AttachSharedMemory(context.Background(), "m", sharedBytes)
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, machine.FeatureSharedMemory)
	assert.Zero(t, e.driver.Calls("attach-shared-memory"))
	assert.Zero(t, shared.Made())
	assert.Zero(t, e.requireState(t, "m", machine.StateRunning).SharedMemoryBytes)
}

func TestAttachSharedMemory_AFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"make", "attach-shared-memory", "find-shared-memory"} {
		t.Run(step, func(t *testing.T) {
			e, shared := sharingEnv()
			e.inState(t, "m", machine.StateRunning)
			for _, f := range []interface{ FailAt(string, error) }{shared, e.driver, e.guest} {
				f.FailAt(step, errBoom)
			}
			require.ErrorIs(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes), machine.ErrFailed)
			assert.Zero(t, e.requireState(t, "m", machine.StateRunning).SharedMemoryBytes)
			assert.False(t, e.vmmShares(t, "m"))
			assert.Zero(t, shared.Size("m"))
		})
	}
}

// A guest that says nothing about its shared memory holds up a stop, a pause or a
// delete no longer than the bound of its answers, however many calls wait for it.
func TestSharedMemory_ASilentGuestHoldsUpNoStop(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		silent, name string
		has          bool
		call         func(machine.Service) error
	}{
		{"release-shared-memory", "a detach", true, func(s machine.Service) error { return s.DetachSharedMemory(ctx, "m") }},
		{"find-shared-memory", "an attach", false, func(s machine.Service) error { return s.AttachSharedMemory(ctx, "m", sharedBytes) }},
		{"find-shared-memory", "a repeated attach", true, func(s machine.Service) error { return s.AttachSharedMemory(ctx, "m", sharedBytes) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, shared := sharingEnv()
			e.inState(t, "m", machine.StateRunning)
			svc := e.reopenedWith(t, machine.WithSharedMemory(shared), machine.AskingAboutSharedMemoryFor(50*time.Millisecond))
			if c.has {
				require.NoError(t, svc.AttachSharedMemory(ctx, "m", sharedBytes))
			}
			before := e.guest.Calls(c.silent)
			e.guest.Silence(c.silent, true)
			called := make(chan error, 3)
			for range cap(called) {
				go func() { called <- c.call(svc) }()
			}
			require.Eventually(t, func() bool { return e.guest.Calls(c.silent) > before }, 10*time.Second, time.Millisecond)

			ended := make(chan error, 1)
			go func() { ended <- errors.Join(svc.Stop(ctx, "m", 0), svc.Delete(ctx, "m")) }()
			select {
			case err := <-ended:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				require.Fail(t, "the stop waits for the guest")
			}
			require.ErrorIs(t, <-called, machine.ErrFailed)
			assert.Zero(t, shared.Size("m"))
		})
	}
}

func TestSharedMemory_NoRoomIsExhaustedAndNoStart(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	shared.FailAt("make", machine.ErrSharedMemoryExhausted)
	e.inState(t, "running", machine.StateRunning)
	requireKind(t, e.svc.AttachSharedMemory(ctx, "running", sharedBytes), machine.ErrExhausted)
	e.created(t, "m")
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	requireKind(t, e.svc.Start(ctx, "m"), machine.ErrExhausted)
	e.requireState(t, "m", machine.StateCreated)
	_, tap := e.net.Applied("m")
	assert.False(t, tap)

	shared.Heal("make")
	e.guest.FailAt("find-shared-memory", errBoom)
	requireKind(t, e.svc.Start(ctx, "m"), machine.ErrFailed)
	assert.Equal(t, 1, shared.Made())
	assert.Zero(t, shared.Size("m"), "a start that fails after it was made frees it")
}

func TestSharedMemory_ASnapshotRecordsTheSizeAndARestoreMakesItAnew(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "m", machine.StateCreated)
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	require.NoError(t, e.svc.Start(ctx, "m"))
	require.NoError(t, e.svc.Snapshot(ctx, "m", "snap", "r"))
	require.NoError(t, e.svc.Stop(ctx, "m", time.Second))

	require.NoError(t, e.svc.RestoreSnapshot(ctx, "copy", "r-copy", "snap", machine.NetworkPolicy{}))
	assert.EqualValues(t, sharedBytes, e.requireState(t, "copy", machine.StateRunning).SharedMemoryBytes)
	assert.EqualValues(t, sharedBytes, shared.Size("copy"))
	assert.Equal(t, 2, shared.Made(), "one for the start, one for the restore")
	assert.Equal(t, "/shared-memory/copy", e.driver.RestoredWith("copy").SharedDir)
	assert.Equal(t, 1, e.driver.Calls("attach-shared-memory"), "the restored VMM has the device")
	requireKind(t, e.svc.AttachSharedMemory(ctx, "copy", 2*sharedBytes), machine.ErrPreconditionFailed)
	require.NoError(t, e.svc.Start(ctx, "m"))
	from, copied := e.opened(t, e.svc, "m"), e.opened(t, e.svc, "copy")
	assert.NotEqual(t, from.Run, copied.Run, "a restore begins a run")
	assert.NotEqual(t, from.ID, copied.ID)

	e.driver.FailAt("restore", errBoom)
	require.Error(t, e.svc.RestoreSnapshot(ctx, "failed", "r-failed", "snap", machine.NetworkPolicy{}))
	ids, err := shared.List()
	require.NoError(t, err)
	assert.Equal(t, []machine.MachineID{"copy", "m"}, ids, "a restore that failed leaves none")
	e.driver.Heal("restore")

	for _, id := range ids {
		require.NoError(t, e.svc.Stop(ctx, id, 0))
		require.NoError(t, e.svc.Delete(ctx, id))
	}
	requireKind(t, e.reopened(t).RestoreSnapshot(ctx, "elsewhere", "r2", "snap", machine.NetworkPolicy{}), machine.ErrPreconditionFailed)
}

func TestSharedMemory_AfterMicadRestarts(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	for _, id := range []machine.MachineID{"kept", "stopped", "lost"} {
		e.created(t, id)
		require.NoError(t, e.svc.AttachSharedMemory(ctx, id, sharedBytes))
		require.NoError(t, e.svc.Start(ctx, id))
	}
	require.NoError(t, e.svc.Stop(ctx, "stopped", time.Second))
	_, err := shared.Dir("unrecorded")
	require.NoError(t, err)
	shared.Lose("lost")
	kept := e.opened(t, e.svc, "kept")
	made := shared.Made()

	again := e.reopenedWith(t, machine.WithSharedMemory(shared))
	assert.Equal(t, kept, e.opened(t, again, "kept"), "the same run and memory")
	_, err = again.OpenSharedMemory(ctx, "lost")
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, "stop and start")
	require.NoError(t, again.AttachSharedMemory(ctx, "lost", sharedBytes), "the VMM has it")
	assert.Equal(t, made, shared.Made(), "no second memory the guest does not see")
	ids, err := shared.List()
	require.NoError(t, err)
	assert.Equal(t, []machine.MachineID{"kept", "stopped"}, ids)

	require.NoError(t, again.Stop(ctx, "lost", time.Second))
	require.NoError(t, again.Start(ctx, "lost"))
	e.opened(t, again, "lost") // The control: its next start gives it memory again.
}

// A micad that ended at any step leaves what the next start puts right.
func TestSharedMemory_WhatAnEndedMicadLeftIsSettled(t *testing.T) {
	ctx := context.Background()
	leave := func(t *testing.T, shared *memory.SharedMemory, id machine.MachineID) {
		t.Helper()
		_, err := shared.Dir(id)
		require.NoError(t, err)
		require.NoError(t, shared.Make(id, someUser, sharedBytes))
	}
	held := func(t *testing.T, shared *memory.SharedMemory) []machine.MachineID {
		t.Helper()
		ids, err := shared.List()
		require.NoError(t, err)
		return ids
	}
	reopen := func(t *testing.T, e *env, shared *memory.SharedMemory) {
		t.Helper()
		e.svc = e.reopenedWith(t, machine.WithSharedMemory(shared))
	}

	t.Run("the VMM ended meanwhile", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateRunning)
		require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
		require.NoError(t, e.sup.Terminate(ctx, "m"))
		reopen(t, e, shared)
		e.requireState(t, "m", machine.StateStopped)
		assert.Zero(t, shared.Size("m"))
	})
	t.Run("a stop was recorded and the memory not freed", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateStopped)
		leave(t, shared, "m")
		reopen(t, e, shared)
		assert.Zero(t, shared.Size("m"))
		assert.Equal(t, []machine.MachineID{"m"}, held(t, shared))
	})
	t.Run("a VMM no record holds keeps its own", func(t *testing.T) {
		e, shared := sharingEnv()
		require.NoError(t, e.sup.Start(ctx, "ghost", someProcess, someUser))
		leave(t, shared, "ghost")
		leave(t, shared, "nobody")
		reopen(t, e, shared)
		require.Equal(t, []machine.MachineID{"ghost"}, e.svc.Orphans(ctx))
		assert.Equal(t, []machine.MachineID{"ghost"}, held(t, shared), "nobody's is removed")
		assert.EqualValues(t, sharedBytes, shared.Size("ghost"))
	})
	t.Run("a VMM whose start was not recorded is ended and its tap stays", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateCreated)
		require.NoError(t, e.sup.Start(ctx, "m", someProcess, someUser))
		leave(t, shared, "m")
		e.net.FailAt("withdraw", errBoom)
		reopen(t, e, shared)
		e.requireState(t, "m", machine.StateFaulted)
		assert.Zero(t, shared.Size("m"))
	})
	t.Run("an attach was recorded and the VMM has none", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateRunning)
		require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
		require.NoError(t, e.driver.DetachSharedMemory(ctx, "m"))
		reopen(t, e, shared)
		assert.Zero(t, e.requireState(t, "m", machine.StateRunning).SharedMemoryBytes)
		assert.Zero(t, shared.Size("m"))
	})
	t.Run("the VMM has it and the guest may not", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateRunning)
		require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
		found := e.guest.Calls("find-shared-memory")
		reopen(t, e, shared)
		machine.FindRestored(ctx, e.svc)
		machine.FindRestored(ctx, e.svc)
		assert.Equal(t, found+1, e.guest.Calls("find-shared-memory"), "once")
		e.guest.Refuse("find-shared-memory", errBoom)
		reopen(t, e, shared)
		machine.FindRestored(ctx, e.svc)
		assert.Contains(t, e.requireState(t, "m", machine.StateFaulted).FailureReason, "could not find it after micad restarted")
		reopen(t, e, shared)
		e.requireState(t, "m", machine.StateFaulted)
	})
	t.Run("the memory is another by the time the guest is asked", func(t *testing.T) {
		e, shared := sharingEnv()
		e.inState(t, "m", machine.StateRunning)
		require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
		reopen(t, e, shared)
		require.NoError(t, e.svc.DetachSharedMemory(ctx, "m"))
		require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
		found := e.guest.Calls("find-shared-memory")
		machine.FindRestored(ctx, e.svc)
		assert.Equal(t, found, e.guest.Calls("find-shared-memory"))
	})
	t.Run("a restore was cut short", func(t *testing.T) {
		e, shared := sharingEnv()
		e.snapshotted(t, "p", machine.StateRunning)
		require.NoError(t, e.sup.Start(ctx, "q", someProcess, someUser))
		require.NoError(t, e.store.Save(ctx, machine.Record{ID: "q", Request: machine.Request{
			ID: "cut", Snapshot: "snap", Interrupted: true, Failure: &machine.Error{Kind: machine.ErrFailed, Reason: "micad ended"},
		}}))
		leave(t, shared, "q")
		e.sup.FailAt("terminate", errBoom)
		reopen(t, e, shared)
		assert.EqualValues(t, sharedBytes, shared.Size("q"), "its VMM may still run")

		e.sup.Heal("terminate")
		e.created(t, "q")
		assert.NotContains(t, held(t, shared), machine.MachineID("q"))
	})
}

func TestSharedMemory_ANodeWithoutTheSectionRefusesToStartWhileAMachineHasSome(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "running", machine.StateRunning)
	e.inState(t, "stopped", machine.StateStopped)
	e.inState(t, "without", machine.StateStopped)
	for _, id := range []machine.MachineID{"running", "stopped"} {
		require.NoError(t, e.svc.AttachSharedMemory(ctx, id, sharedBytes))
	}
	bare := func() error {
		return machine.NewService(e.driver, e.sup, e.net, e.disks, e.images, e.snaps, e.guest, e.clock, e.store, e.permit, machine.NewUIDs(machine.UIDRange{First: 1000, Count: 256}), e.events, machine.WithKernels(memory.Kernels())).Restore(ctx, time.Now().Add(time.Second))
	}
	err := bare()
	require.ErrorContains(t, err, "running, stopped")
	assert.ErrorContains(t, err, "shared_memory")
	_, alive := e.sup.Running("running")
	assert.True(t, alive, "nothing is changed")
	assert.EqualValues(t, sharedBytes, shared.Size("running"))

	require.NoError(t, e.svc.DetachSharedMemory(ctx, "running"))
	require.NoError(t, e.svc.DetachSharedMemory(ctx, "stopped"))
	require.NoError(t, bare(), "the way out")
}

func TestSharesMemory_ComparesVersionsAsNumbers(t *testing.T) {
	info := machine.DriverInfo{SharedMemoryFrom: "54.1"}
	for version, want := range map[string]bool{
		"54.1": true, "54.1.0": true, "54.2": true, "54.10": true, "55": true, "100.0": true,
		"54.0": false, "54": false, "54.0.9": false, "9.9": false, "": false, "54.x": false, "v54.2": false,
	} {
		assert.Equal(t, want, info.SharesMemory(version), "%q", version)
	}
	assert.True(t, machine.DriverInfo{}.SharesMemory("0"), "a Driver that names no version")
}

func TestSharedMemory_IsRefusedInAnOlderVMM(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "running", machine.StateRunning)
	e.inState(t, "stopped", machine.StateStopped)
	e.created(t, "with")
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "with", sharedBytes))
	require.NoError(t, e.svc.Start(ctx, "with"))
	require.NoError(t, e.svc.Snapshot(ctx, "with", "snap", "r"))
	require.NoError(t, e.svc.Stop(ctx, "with", time.Second))
	made := shared.Made()
	as := func(version, from string) {
		info := e.driver.Info()
		info.Version, info.SharedMemoryFrom = version, from
		e.driver = memory.NewDriver(info)
		e.svc = e.reopenedWith(t, machine.WithSharedMemory(shared))
	}

	as("1", "2")
	requireKind(t, e.svc.AttachSharedMemory(ctx, "stopped", sharedBytes), machine.ErrUnsupported)
	requireKind(t, e.svc.Start(ctx, "with"), machine.ErrUnsupported)
	err := e.svc.RestoreSnapshot(ctx, "copy", "r-copy", "snap", machine.NetworkPolicy{})
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.Equal(t, made, shared.Made())

	as("2", "2")
	err = e.svc.AttachSharedMemory(ctx, "running", sharedBytes)
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, "runs in inmem 1")
	assert.Equal(t, made, shared.Made())
	require.NoError(t, e.svc.Stop(ctx, "running", time.Second))
	require.NoError(t, e.svc.Start(ctx, "running"))
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "running", sharedBytes), "control: a start runs it in the node's")
	require.NoError(t, e.svc.Start(ctx, "with"))
}

// A busy guest is not lost for the memory a device of it uses.
func TestSharedMemory_AGuestThatDoesNotAnswerAfterMicadRestartsIsKept(t *testing.T) {
	const find = "find-shared-memory"
	for name, quiet := range map[string]func(*memory.Guest){
		"it is late":        func(g *memory.Guest) { g.Silence(find, true) },
		"it is not reached": func(g *memory.Guest) { g.FailAt(find, errBoom) },
	} {
		for next, call := range map[string]func(machine.Service) error{
			"attach": func(s machine.Service) error { return s.AttachSharedMemory(context.Background(), "m", sharedBytes) },
			"detach": func(s machine.Service) error { return s.DetachSharedMemory(context.Background(), "m") },
		} {
			t.Run(name+", then "+next, func(t *testing.T) {
				e, shared := sharingEnv()
				e.inState(t, "m", machine.StateRunning)
				require.NoError(t, e.svc.AttachSharedMemory(context.Background(), "m", sharedBytes))
				before := e.opened(t, e.svc, "m")
				asked := e.guest.Calls(find)
				quiet(e.guest)
				e.svc = e.reopenedWith(t, machine.WithSharedMemory(shared), machine.AskingAboutSharedMemoryFor(50*time.Millisecond))
				assert.Equal(t, asked, e.guest.Calls(find), "micad's start asks no guest")

				ctx, cancel := context.WithCancel(context.Background())
				watched := make(chan struct{})
				go func() { defer close(watched); e.svc.Watch(ctx) }()
				require.Eventually(t, func() bool { return e.guest.Calls(find) == asked+1 }, 10*time.Second, time.Millisecond)
				// It waits for the lock the guest's answer is awaited under.
				assert.Equal(t, before, e.opened(t, e.svc, "m"), "the same run and memory")
				cancel()
				<-watched
				assert.EqualValues(t, sharedBytes, e.requireState(t, "m", machine.StateRunning).SharedMemoryBytes)
				assert.EqualValues(t, sharedBytes, shared.Size("m"))

				e.guest.Silence(find, false)
				e.guest.Heal(find)
				require.NoError(t, call(e.svc))
				if next == "attach" {
					assert.Equal(t, asked+2, e.guest.Calls(find), "it is asked again")
					assert.EqualValues(t, sharedBytes, shared.Size("m"))
				} else {
					assert.Zero(t, shared.Size("m"))
				}
				e.requireState(t, "m", machine.StateRunning)
			})
		}
	}
}

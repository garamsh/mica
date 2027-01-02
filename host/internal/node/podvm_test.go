package node

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

var oneHostVM = PodVM{ID: "vm-1", Handler: testHandler, Namespace: "team-a", Name: "ws-1", UID: "uid-1"}

// oneHostShim serves no socket: the calls are made in the process, as one host
// makes them, over the state file at path.
func oneHostShim(t *testing.T, path string, client v1alpha2.RuntimeServiceClient) *Shim {
	t.Helper()
	shim, err := NewShim(path, Runtimes{testHandler: client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, newFakeCluster(map[string]*Pod{"team-a/ws-1": fourContainerPod()})))
	return shim
}

func startOf(t *testing.T, shim *Shim, id string) {
	t.Helper()
	_, err := shim.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
}

// runningPodVM answers a Shim whose vm-1 runs the container c-1 named ws.
func runningPodVM(t *testing.T) (*fakeRuntime, *Shim) {
	t.Helper()
	rt := newFakeRuntime()
	shim := oneHostShim(t, filepath.Join(t.TempDir(), "state.json"), rt.serve(t))
	require.NoError(t, shim.CreateVM(t.Context(), oneHostVM))
	startOf(t, shim, "vm-1")
	require.NoError(t, shim.CreateContainer(t.Context(), "vm-1", "c-1", ContainerRun{Name: "ws", Image: podImage}))
	startOf(t, shim, "c-1")
	return rt, shim
}

func reaches(t *testing.T, shim *Shim, id string, phase Phase) Standing {
	t.Helper()
	require.Eventually(t, func() bool {
		at, held := shim.Standing(id)
		return held && at.Phase == phase
	}, 10*time.Second, 5*time.Millisecond, "%s is %s", id, phase)
	at, _ := shim.Standing(id)
	return at
}

func TestCreateContainer_AsksWhatTheRunSaysAndNothingOfAnImageItLeavesOut(t *testing.T) {
	rt := newFakeRuntime()
	shim := oneHostShim(t, filepath.Join(t.TempDir(), "state.json"), rt.serve(t))
	require.NoError(t, shim.CreateVM(t.Context(), oneHostVM))
	startOf(t, shim, "vm-1")
	require.NoError(t, shim.CreateContainer(t.Context(), "vm-1", "c-1", ContainerRun{Name: "ws", Image: podImage}))
	require.NoError(t, shim.CreateContainer(t.Context(), "vm-1", "c-2", ContainerRun{
		Name: "worker", Image: podImage, Command: []string{"sh"}, Args: []string{"-c", "true"}, Env: map[string]string{"B": "2", "A": "1"},
		User: "1000", AdditionalGids: []uint32{7}, WorkingDir: "/w", Capabilities: []string{"CAP_KILL"}, NoNewPrivileges: true, ReadOnlyRoot: true,
		CPULimitMillis: 500, MemoryLimitBytes: 1 << 30,
	}))

	require.NotNil(t, rt.container("vm-1", "c-1"))
	bare := rt.container("vm-1", "c-1").req
	assert.Empty(t, bare.GetCommand(), "the image's own command runs")
	assert.Empty(t, bare.GetUser(), "the image's own user runs it")
	assert.Empty(t, bare.GetWorkingDir())
	assert.True(t, bare.GetCapabilitiesSet(), "no capability is the set, not the guest's default")
	full := rt.container("vm-1", "c-2").req
	assert.Equal(t, []string{"sh"}, full.GetCommand())
	assert.Equal(t, []string{"-c", "true"}, full.GetArgs())
	require.Len(t, full.GetEnv(), 2)
	assert.Equal(t, "A", full.GetEnv()[0].GetName(), "sorted, so the same run is the same request")
	assert.Equal(t, "1000", full.GetUser())
	assert.Equal(t, []uint32{7}, full.GetAdditionalGids())
	assert.Equal(t, "/w", full.GetWorkingDir())
	assert.Equal(t, []string{"CAP_KILL"}, full.GetCapabilities())
	assert.True(t, full.GetNoNewPrivileges())
	assert.True(t, full.GetReadOnlyRoot())
	assert.Equal(t, uint64(500), full.GetCpuLimitMillis())
	assert.Equal(t, uint64(1<<30), full.GetMemoryLimitBytes())
}

func TestCreateVM_RefusesAMicadTheHostLacksAndAPodNobodyHas(t *testing.T) {
	rt := newFakeRuntime()
	shim := oneHostShim(t, filepath.Join(t.TempDir(), "state.json"), rt.serve(t))
	other := oneHostVM
	other.Handler = "another"
	assert.Equal(t, codes.FailedPrecondition, status.Code(shim.CreateVM(t.Context(), other)))
	other = oneHostVM
	other.Name = "nobody"
	assert.Equal(t, codes.Unavailable, status.Code(shim.CreateVM(t.Context(), other)))
	_, held := shim.Standing("vm-1")
	assert.False(t, held)

	require.NoError(t, shim.CreateVM(t.Context(), oneHostVM), "the control")
}

func TestStartAgain_RunsTheVMAndWhatItsEndCutShortOnWhatTheyWrote(t *testing.T) {
	rt, shim := runningPodVM(t)
	require.NoError(t, shim.CreateContainer(t.Context(), "vm-1", "c-2", ContainerRun{Name: "worker", Image: podImage}))
	startOf(t, shim, "c-2")
	rt.endContainer("vm-1", "c-2", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3})
	own := reaches(t, shim, "c-2", PhaseEnded)
	assert.Equal(t, Standing{Phase: PhaseEnded, Status: 3, EndedAt: own.EndedAt, Name: "worker"}, own)

	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "vm-1", PhaseEnded)
	cut := reaches(t, shim, "c-1", PhaseEnded)
	assert.True(t, cut.WithVM)
	assert.Equal(t, uint32(exitVMFaulted), cut.Status)
	assert.Equal(t, codes.FailedPrecondition, status.Code(shim.StartAgain(t.Context(), "c-1")), "its VM does not run")

	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	require.NoError(t, shim.StartAgain(t.Context(), "c-1"))
	assert.Equal(t, Standing{Phase: PhaseRunning, Name: "ws"}, reaches(t, shim, "c-1", PhaseRunning))
	assert.Equal(t, codes.FailedPrecondition, status.Code(shim.StartAgain(t.Context(), "c-2")), "it ended of itself")
	assert.Equal(t, codes.FailedPrecondition, status.Code(shim.StartAgain(t.Context(), "c-1")), "it runs")
	calls := rt.callsMade()
	assert.NotContains(t, calls, "DeleteMachine vm-1")
	assert.NotContains(t, calls, "DeleteContainer vm-1 c-1")

	// The VM and the container are watched as at their first start.
	rt.endContainer("vm-1", "c-1", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 4})
	assert.Equal(t, uint32(4), reaches(t, shim, "c-1", PhaseEnded).Status)
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "vm-1", PhaseEnded)
}

// micad gives a container whose VM ended under it the code 255, which a process
// can end with too.
func TestEndedWithVM_TellsTheVMsEndFromAProcessThatEndsWith255(t *testing.T) {
	exited := func(code int32, reason string) *v1alpha2.ExecRecord {
		return &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: code, Reason: reason}
	}
	assert.True(t, endedWithVM(exited(exitVMFaulted, "the Machine ended under the container")))
	assert.True(t, endedWithVM(&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT}))
	assert.False(t, endedWithVM(exited(exitVMFaulted, "")))
	assert.False(t, endedWithVM(exited(0, "")))
	assert.False(t, endedWithVM(nil), "nothing says what became of it")
}

func TestStartAgain_StopsAFaultedVMFirst(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_FAULTED)
	reaches(t, shim, "vm-1", PhaseEnded)
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	calls := rt.callsMade()
	assert.Equal(t, []string{"StopMachine vm-1", "StartMachine vm-1"}, calls[len(calls)-2:])
}

func TestStopVM_LeavesTheVMAndItsContainersToBeStartedAgain(t *testing.T) {
	rt, shim := runningPodVM(t)
	require.NoError(t, shim.StopVM(t.Context(), "vm-1"))
	reaches(t, shim, "vm-1", PhaseEnded)
	assert.True(t, reaches(t, shim, "c-1", PhaseEnded).WithVM)
	rt.mu.Lock()
	assert.Equal(t, StopGrace, rt.graces["vm-1"], "the guest writes out what it holds")
	rt.mu.Unlock()
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	require.NoError(t, shim.StartAgain(t.Context(), "c-1"))
	reaches(t, shim, "c-1", PhaseRunning)
	assert.NotContains(t, rt.callsMade(), "DeleteContainer vm-1 c-1")
	assert.Equal(t, codes.NotFound, status.Code(shim.StopVM(t.Context(), "vm-2")))
}

func TestStartAgain_LeavesAVMThatWasKilled(t *testing.T) {
	_, shim := runningPodVM(t)
	_, err := shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "vm-1", Signal: sigKill})
	require.NoError(t, err)
	reaches(t, shim, "vm-1", PhaseEnded)
	assert.Equal(t, codes.FailedPrecondition, status.Code(shim.StartAgain(t.Context(), "vm-1")))
}

func TestStartAgain_TakesAContainerThatRanAgainAndEndedAsStarted(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "c-1", PhaseEnded)
	reaches(t, shim, "vm-1", PhaseEnded)
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	// An earlier call had started it, and was cut off before it was recorded.
	_, err := rt.StartContainer(t.Context(), &v1alpha2.StartContainerRequest{MachineId: "vm-1", Name: "c-1"})
	require.NoError(t, err)
	rt.endContainer("vm-1", "c-1", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 5})
	require.NoError(t, shim.StartAgain(t.Context(), "c-1"))
	require.Eventually(t, func() bool {
		at, _ := shim.Standing("c-1")
		return at.Phase == PhaseEnded && at.Status == 5 && !at.WithVM
	}, 10*time.Second, 5*time.Millisecond)
}

// The guest's agent ended and its VM did not, and then micad starts the container no more.
func TestStartAgain_SaysThatAContainerCutShortInAVMThatRunsEndedForGood(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.endContainer("vm-1", "c-1", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT, Reason: "the Guest Agent ended"})
	assert.True(t, reaches(t, shim, "c-1", PhaseEnded).WithVM, "the control: only micad knows that the VM did not end")
	require.NoError(t, shim.StartAgain(t.Context(), "c-1"))
	at, _ := shim.Standing("c-1")
	assert.Equal(t, PhaseEnded, at.Phase)
	assert.False(t, at.WithVM)
	assert.Equal(t, uint32(exitVMFaulted), at.Status)
}

func TestStartAgain_IsRefusedWhileTheVMIsDownAgain(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "vm-1", PhaseEnded)
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	rt.mu.Lock()
	rt.machines["vm-1"] = v1alpha2.MachineState_MACHINE_STATE_STOPPED
	rt.mu.Unlock()
	require.Error(t, shim.StartAgain(t.Context(), "c-1"))
	at, _ := shim.Standing("c-1")
	assert.True(t, at.WithVM, "it is started again with its VM")
}

func TestSettle_AContainerToldToEndEndedByTheSignal(t *testing.T) {
	rt, shim := runningPodVM(t)
	shim.mu.Lock()
	shim.recs.Containers["c-1"].Proc.Signalled = 15
	shim.mu.Unlock()
	rt.endContainer("vm-1", "c-1", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT, Reason: "the Guest Agent ended"})
	at := reaches(t, shim, "c-1", PhaseEnded)
	assert.Equal(t, uint32(signalExitOffset+15), at.Status)
	assert.False(t, at.WithVM)
}

// What was read of the Machine before the container ran again says that it
// ended, and is not its end.
func TestSettle_LeavesAnEndReadBeforeTheContainerRanAgain(t *testing.T) {
	_, shim := runningPodVM(t)
	before := &v1alpha2.Machine{Containers: []*v1alpha2.Container{{Name: "c-1", State: v1alpha2.ContainerState_CONTAINER_STATE_EXITED, Exit: &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT}}}}
	shim.mu.Lock()
	shim.restarts["vm-1"] += 2
	now := shim.restarts["vm-1"]
	shim.relayed["c-1"] = nil
	shim.mu.Unlock()
	shim.settle("vm-1", "vm-1", now-2, before)
	at, _ := shim.Standing("c-1")
	assert.Equal(t, PhaseRunning, at.Phase)
	shim.settle("vm-1", "vm-1", now, before)
	at, _ = shim.Standing("c-1")
	assert.Equal(t, PhaseEnded, at.Phase, "the control: a read of now is its end")
}

func TestStart_OfAContainerAnEarlierRunStartedFindsItRunning(t *testing.T) {
	rt := newFakeRuntime()
	path, client := filepath.Join(t.TempDir(), "state.json"), rt.serve(t)
	first := oneHostShim(t, path, client)
	require.NoError(t, first.CreateVM(t.Context(), oneHostVM))
	startOf(t, first, "vm-1")
	for id, name := range map[string]string{"c-1": "ws", "c-2": "worker", "c-3": "proxy"} {
		require.NoError(t, first.CreateContainer(t.Context(), "vm-1", id, ContainerRun{Name: name, Image: podImage}))
	}
	first.Close()
	// c-1 was started and has ended, c-3 is gone from the Machine, and neither was recorded.
	_, err := rt.StartContainer(context.Background(), &v1alpha2.StartContainerRequest{MachineId: "vm-1", Name: "c-1"})
	require.NoError(t, err)
	rt.endContainer("vm-1", "c-1", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 6})
	_, err = rt.DeleteContainer(context.Background(), &v1alpha2.DeleteContainerRequest{MachineId: "vm-1", Name: "c-3"})
	require.NoError(t, err)

	second := oneHostShim(t, path, client)
	startOf(t, second, "c-1")
	assert.Equal(t, uint32(6), reaches(t, second, "c-1", PhaseEnded).Status, "it is not run a second time")
	startOf(t, second, "c-2")
	reaches(t, second, "c-2", PhaseRunning)
	_, err = second.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "c-3"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// The host went down between a container's create and its start.
func TestStart_RunsAContainerWhoseVMEndedBeforeItStarted(t *testing.T) {
	rt := newFakeRuntime()
	path, client := filepath.Join(t.TempDir(), "state.json"), rt.serve(t)
	first := oneHostShim(t, path, client)
	require.NoError(t, first.CreateVM(t.Context(), oneHostVM))
	startOf(t, first, "vm-1")
	for id, name := range map[string]string{"c-1": "ws", "c-2": "worker"} {
		require.NoError(t, first.CreateContainer(t.Context(), "vm-1", id, ContainerRun{Name: name, Image: podImage}))
	}
	first.Close()
	// c-2 was started, and its program was not there.
	_, err := rt.StartContainer(context.Background(), &v1alpha2.StartContainerRequest{MachineId: "vm-1", Name: "c-2"})
	require.NoError(t, err)
	rt.endContainer("vm-1", "c-2", "", &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: "no such file"})
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)

	second := oneHostShim(t, path, client)
	reaches(t, second, "vm-1", PhaseEnded)
	require.NoError(t, second.StartAgain(t.Context(), "vm-1"))
	startOf(t, second, "c-1")
	assert.Contains(t, rt.callsMade(), "StartContainer vm-1 c-1")
	reaches(t, second, "c-1", PhaseRunning)
	startOf(t, second, "c-2")
	assert.Equal(t, uint32(exitNotStarted), reaches(t, second, "c-2", PhaseEnded).Status, "the control: what did not start of itself is not run again")
}

// wakes answers what a call for the running VM vm-1 meets.
func wakes(t *testing.T, shim *Shim) error {
	t.Helper()
	_, err := wakeVM(t.Context(), shim.vmOfKey("vm-1"))
	return err
}

func TestSuspendVM_NoCallWakesTheVMUntilItIsResumed(t *testing.T) {
	rt := newFakeRuntime()
	path, client := filepath.Join(t.TempDir(), "state.json"), rt.serve(t)
	shim := oneHostShim(t, path, client)
	require.NoError(t, shim.CreateVM(t.Context(), oneHostVM))
	startOf(t, shim, "vm-1")
	require.NoError(t, shim.CreateContainer(t.Context(), "vm-1", "c-1", ContainerRun{Name: "ws", Image: podImage}))
	startOf(t, shim, "c-1")

	require.NoError(t, shim.SuspendVM(t.Context(), "vm-1"))
	slept := Standing{Phase: PhaseRunning, Asleep: ReasonNodeSnapshot, Held: true}
	at, _ := shim.Standing("vm-1")
	assert.Equal(t, slept, at)
	assert.Empty(t, rt.machines, "its memory is given back")
	require.NoError(t, shim.SuspendVM(t.Context(), "vm-1"), "a call that was cut off is repeated")
	require.ErrorIs(t, wakes(t, shim), errNotAwake)
	require.Error(t, shim.CreateContainer(t.Context(), "vm-1", "c-2", ContainerRun{Name: "worker", Image: podImage}))

	shim.Close()
	shim = oneHostShim(t, path, client)
	at, _ = shim.Standing("vm-1")
	assert.Equal(t, slept, at)
	require.ErrorIs(t, wakes(t, shim), errNotAwake, "a mica-host started again holds it on")

	rt.mu.Lock()
	rt.restoreErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED, "no memory")
	rt.mu.Unlock()
	require.Error(t, shim.ResumeVM(t.Context(), "vm-1"))
	at, _ = shim.Standing("vm-1")
	assert.Equal(t, slept, at, "one that did not wake is held on")
	rt.mu.Lock()
	rt.restoreErr = nil
	rt.mu.Unlock()
	require.NoError(t, shim.ResumeVM(t.Context(), "vm-1"))
	at, _ = shim.Standing("vm-1")
	assert.Equal(t, Standing{Phase: PhaseRunning}, at)
	assert.True(t, shim.HoldsMachine("vm-1-r1"), "the Machine it was restored as")
	assert.False(t, shim.HoldsMachine("vm-1"))
	require.NoError(t, wakes(t, shim))
	reaches(t, shim, "c-1", PhaseRunning)

	require.NoError(t, shim.SuspendVM(t.Context(), "vm-1"), "a second time")
	_, err := shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "vm-1", Signal: sigKill})
	require.NoError(t, err)
	_, err = shim.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "c-1"})
	require.NoError(t, err)
	require.NoError(t, shim.DeleteVM(t.Context(), oneHostVM))
	assert.Empty(t, rt.machines)
	assert.Empty(t, rt.heldSnapshots(), "nothing of its sleeps is left")
}

func TestSuspendVM_HoldsInMemoryAVMThatDoesNotGoToTheDisk(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.mu.Lock()
	rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED, "no room")
	rt.mu.Unlock()
	require.ErrorContains(t, shim.SuspendVM(t.Context(), "vm-1"), "no room")
	at, _ := shim.Standing("vm-1")
	assert.Equal(t, Standing{Phase: PhaseRunning, Asleep: ReasonPaused, Held: true}, at)
	require.ErrorIs(t, wakes(t, shim), errNotAwake)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("vm-1"))

	rt.mu.Lock()
	rt.snapshotErr = nil
	rt.mu.Unlock()
	require.NoError(t, shim.SuspendVM(t.Context(), "vm-1"), "it goes there at a later try")
	at, _ = shim.Standing("vm-1")
	assert.Equal(t, ReasonNodeSnapshot, at.Asleep)
}

func TestStartAgain_OfASuspendedVMThatEndedLetsCallsWakeIt(t *testing.T) {
	rt, shim := runningPodVM(t)
	rt.mu.Lock()
	rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED, "no room")
	rt.mu.Unlock()
	require.Error(t, shim.SuspendVM(t.Context(), "vm-1"))
	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "vm-1", PhaseEnded)
	require.Error(t, shim.SuspendVM(t.Context(), "vm-1"))
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	require.NoError(t, wakes(t, shim))
}

func TestDeleteVM_DeletesTheVMWhetherItWasRecordedOrNot(t *testing.T) {
	rt, shim := runningPodVM(t)
	require.NoError(t, shim.CreateVM(t.Context(), PodVM{ID: "vm-2", Handler: testHandler, Namespace: "team-a", Name: "ws-1", UID: "uid-1"}), "the control")
	for _, id := range []string{"c-1", "vm-1"} {
		_, err := shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: id, Signal: 9})
		require.NoError(t, err)
		reaches(t, shim, id, PhaseEnded)
	}
	_, err := shim.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "c-1"})
	require.NoError(t, err)
	require.NoError(t, shim.DeleteVM(t.Context(), oneHostVM))
	_, held := shim.Standing("vm-1")
	assert.False(t, held)

	lost := oneHostShim(t, filepath.Join(t.TempDir(), "state.json"), rt.serve(t))
	second := PodVM{ID: "vm-2", Handler: testHandler}
	require.NoError(t, lost.DeleteVM(t.Context(), second), "made, and never recorded")
	rt.mu.Lock()
	assert.Empty(t, rt.machines)
	rt.mu.Unlock()
	require.NoError(t, lost.DeleteVM(t.Context(), second), "gone")
	second.Handler = "another"
	assert.Equal(t, codes.FailedPrecondition, status.Code(lost.DeleteVM(t.Context(), second)))
}

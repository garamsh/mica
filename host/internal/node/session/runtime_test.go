package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapifake"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const testMachine = "m1"

// node is the fake runtime as a client, with what a test changes of its answers.
type node struct {
	v1alpha2.RuntimeServiceClient
	release  uint32
	features []string
	// lose is how many answers of Exec are lost after it ran, and drop keeps Exec from the node.
	lose  int
	drop  bool
	execs int
	// onLost runs after an answer was lost.
	onLost func()
}

func lost() error { return status.Error(codes.Unavailable, "the connection broke") }

func (n *node) Exec(ctx context.Context, r *v1alpha2.ExecRequest, o ...grpc.CallOption) (*v1alpha2.ExecResponse, error) {
	n.execs++
	if n.drop {
		return nil, lost()
	}
	response, err := n.RuntimeServiceClient.Exec(ctx, r, o...)
	if n.lose > 0 {
		n.lose--
		if n.onLost != nil {
			n.onLost()
		}
		return nil, lost()
	}
	return response, err
}

func (n *node) GetRuntimeInfo(ctx context.Context, r *v1alpha2.GetRuntimeInfoRequest, o ...grpc.CallOption) (*v1alpha2.GetRuntimeInfoResponse, error) {
	response, err := n.RuntimeServiceClient.GetRuntimeInfo(ctx, r, o...)
	if err == nil && n.release != 0 {
		response.Release = n.release
	}
	return response, err
}

func (n *node) InspectMachine(ctx context.Context, r *v1alpha2.InspectMachineRequest, o ...grpc.CallOption) (*v1alpha2.InspectMachineResponse, error) {
	response, err := n.RuntimeServiceClient.InspectMachine(ctx, r, o...)
	if err == nil && n.features != nil {
		response.Machine.GuestAgent.Features = n.features
	}
	return response, err
}

func processesOf(n *node, machine string) session.Processes {
	return session.NewRuntimeProcesses(func(_ context.Context, container string) (session.Place, error) {
		return session.Place{Runtime: n, Machine: machine, Container: container}, nil
	})
}

func running(t *testing.T) (*node, session.Processes) {
	t.Helper()
	fake := runtimeapifake.New()
	const image = "sha256:0123456789012345678901234567890123456789012345678901234567890123"
	fake.Provide(image, 64<<20)
	n := &node{RuntimeServiceClient: v1alpha2.NewRuntimeServiceClient(fake.Dial(t))}
	ctx := t.Context()
	_, err := n.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Hour), RenewalNumber: 1})
	require.NoError(t, err)
	_, err = n.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: testMachine, RequestId: "q1", ImageDigest: image, Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28})
	require.NoError(t, err)
	_, err = n.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: testMachine})
	require.NoError(t, err)
	return n, processesOf(n, testMachine)
}

func command(args ...string) *computerv1alpha1.StartProcess {
	return &computerv1alpha1.StartProcess{Command: args}
}

func read(t *testing.T, p session.Processes, ref session.ProcessRef) (string, *computerv1alpha1.ProcessEnd) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out []byte
	end, err := p.Output(ctx, ref, 0, func(_ uint64, _ computerv1alpha1.Output, data []byte) error {
		out = append(out, data...)
		return nil
	})
	require.NoError(t, err)
	return string(out), end
}

func TestRuntimeProcessesRunsACommandWithItsInputAndOutput(t *testing.T) {
	_, p := running(t)
	ref := session.ProcessRef{ID: "copy"}
	spec := command(runtimeapifake.ProgramCopy)
	spec.TakesInput = true
	require.NoError(t, p.Start(t.Context(), ref, spec))
	taken, err := p.WriteInput(t.Context(), ref, 0, []byte("hello"), true)
	require.NoError(t, err)
	assert.EqualValues(t, 5, taken)
	out, end := read(t, p, ref)
	assert.Equal(t, "hello", out)
	assert.Zero(t, end.GetCode())
}

func TestRuntimeProcessesEndsACommandByASignal(t *testing.T) {
	n, p := running(t)
	ref := session.ProcessRef{ID: "wait"}
	require.NoError(t, p.Start(t.Context(), ref, command(runtimeapifake.ProgramWait)))

	_, err := n.PauseMachine(t.Context(), &v1alpha2.PauseMachineRequest{MachineId: testMachine})
	require.NoError(t, err)
	err = p.Signal(t.Context(), ref, 15)
	require.Error(t, err)
	assert.NotErrorIs(t, err, session.ErrNoProcess, "the command of a paused Machine still lives")
	assert.ErrorIs(t, p.Start(t.Context(), session.ProcessRef{ID: "asleep"}, command(runtimeapifake.ProgramWait)), session.ErrAsleep)
	_, err = n.ResumeMachine(t.Context(), &v1alpha2.ResumeMachineRequest{MachineId: testMachine})
	require.NoError(t, err)

	require.NoError(t, p.Signal(t.Context(), ref, 15))
	_, end := read(t, p, ref)
	assert.EqualValues(t, 143, end.GetCode())
	assert.EqualValues(t, 15, end.GetSignal())
	assert.ErrorIs(t, p.Signal(t.Context(), ref, 15), session.ErrNoProcess)
	assert.ErrorIs(t, p.Signal(t.Context(), session.ProcessRef{ID: "none"}, 15), session.ErrNoProcess)
}

func TestRuntimeProcessesStartsNothingWithoutProcessGroups(t *testing.T) {
	for name, change := range map[string]func(*node){
		"an older node":  func(n *node) { n.release = 25 },
		"an older guest": func(n *node) { n.features = []string{"terminal/v1"} },
	} {
		t.Run(name, func(t *testing.T) {
			n, p := running(t)
			change(n)
			err := p.Start(t.Context(), session.ProcessRef{ID: "echo"}, command(runtimeapifake.ProgramEcho))
			assert.ErrorIs(t, err, session.ErrUnsupported)
			assert.Zero(t, n.execs)
		})
	}
}

func TestRuntimeProcessesRunsOnceACommandWhoseStartWasNotAnswered(t *testing.T) {
	n, p := running(t)
	n.lose = 1
	ref := session.ProcessRef{ID: "echo"}
	require.NoError(t, p.Start(t.Context(), ref, command(runtimeapifake.ProgramEcho, "once")))
	out, _ := read(t, p, ref)
	assert.Equal(t, "once\n", out)
	assert.Equal(t, 2, n.execs)
}

// A refusal of the repeat says nothing of the first request, which ran the command here.
func TestRuntimeProcessesDoesNotTakeARefusedRepeatForNotStarted(t *testing.T) {
	n, p := running(t)
	n.lose = 1
	n.onLost = func() {
		_, err := n.PauseMachine(t.Context(), &v1alpha2.PauseMachineRequest{MachineId: testMachine})
		assert.NoError(t, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	err := p.Start(ctx, session.ProcessRef{ID: "wait"}, command(runtimeapifake.ProgramWait))
	require.Error(t, err)
	for _, sure := range []error{session.ErrNotStarted, session.ErrAsleep} {
		assert.NotErrorIs(t, err, sure)
	}
}

// A start the node never answered may still arrive. That there is no such command is answered only
// once the arrival can no longer run it.
func TestRuntimeProcessesSaysACommandWillNotRunOnlyOnceItCannot(t *testing.T) {
	n, p := running(t)
	n.drop = true
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ref := session.ProcessRef{ID: "late"}
	err := p.Start(ctx, ref, command(runtimeapifake.ProgramWait))
	require.Error(t, err)
	for _, sure := range []error{session.ErrNotStarted, session.ErrTooMany, session.ErrAsleep, session.ErrUnsupported} {
		assert.NotErrorIs(t, err, sure)
	}
	err = p.Signal(t.Context(), ref, 9)
	require.Error(t, err)
	assert.NotErrorIs(t, err, session.ErrNoProcess, "nothing has kept the start from arriving")

	n.drop = false
	assert.ErrorIs(t, p.Signal(t.Context(), ref, 9), session.ErrNoProcess)
	_, err = n.RuntimeServiceClient.Exec(t.Context(), &v1alpha2.ExecRequest{
		MachineId: testMachine, ExecId: ref.ID, RequestId: "the first", Command: []string{runtimeapifake.ProgramWait}, ProcessGroup: true,
	})
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, v1alpha2.KindOf(err))
}

// A stopped Machine runs nothing, so a start that was never answered needs no more than that.
func TestRuntimeProcessesHasNoProcessInAStoppedMachine(t *testing.T) {
	n, p := running(t)
	n.drop = true
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ref := session.ProcessRef{ID: "late"}
	require.Error(t, p.Start(ctx, ref, command(runtimeapifake.ProgramWait)))
	_, err := n.StopMachine(t.Context(), &v1alpha2.StopMachineRequest{MachineId: testMachine})
	require.NoError(t, err)
	_, err = p.Output(t.Context(), ref, 0, func(uint64, computerv1alpha1.Output, []byte) error { return nil })
	assert.ErrorIs(t, err, session.ErrNoProcess)
}

func TestRuntimeProcessesTakesUpACommandAnEarlierRunStarted(t *testing.T) {
	n, p := running(t)
	ref := session.ProcessRef{ID: "copy"}
	spec := command(runtimeapifake.ProgramCopy)
	spec.TakesInput = true
	require.NoError(t, p.Start(t.Context(), ref, spec))
	_, err := p.WriteInput(t.Context(), ref, 0, []byte("hel"), false)
	require.NoError(t, err)

	later := processesOf(n, testMachine)
	later.Adopt(ref)
	taken, closed, err := later.InputTaken(t.Context(), ref)
	require.NoError(t, err)
	assert.EqualValues(t, 3, taken)
	assert.False(t, closed)
	_, err = later.WriteInput(t.Context(), ref, taken, []byte("lo"), true)
	require.NoError(t, err)
	_, closed, err = later.InputTaken(t.Context(), ref)
	// The command may have ended already, having read its whole input.
	assert.True(t, closed || err != nil)
	out, end := read(t, later, ref)
	assert.Equal(t, "hello", out)
	assert.Zero(t, end.GetCode())

	// A command saved and never asked of the node is answered as none, once it cannot run.
	unasked := session.ProcessRef{ID: "unasked"}
	later.Adopt(unasked)
	assert.ErrorIs(t, later.Signal(t.Context(), unasked, 15), session.ErrNoProcess)
	assert.Error(t, later.Start(t.Context(), unasked, command(runtimeapifake.ProgramWait)))

	// So is one of a container the Machine does not have.
	ctx := t.Context()
	_, err = n.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: "pod", RequestId: "q2", Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28, Pod: &v1alpha2.PodForm{}})
	require.NoError(t, err)
	_, err = n.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "pod"})
	require.NoError(t, err)
	ofPod := processesOf(n, "pod")
	nowhere := session.ProcessRef{ID: "nowhere", Container: "none"}
	ofPod.Adopt(nowhere)
	assert.ErrorIs(t, ofPod.Signal(ctx, nowhere, 15), session.ErrNoProcess)
}

func TestRuntimeProcessesHasNoProcessInAContainerThatExited(t *testing.T) {
	n, _ := running(t)
	ctx := t.Context()
	machine, err := n.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: testMachine})
	require.NoError(t, err)
	image := machine.GetMachine().GetImageDigest()
	_, err = n.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: "pod", RequestId: "q2", Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28, Pod: &v1alpha2.PodForm{}})
	require.NoError(t, err)
	_, err = n.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "pod"})
	require.NoError(t, err)
	_, err = n.CreateContainer(ctx, &v1alpha2.CreateContainerRequest{MachineId: "pod", RequestId: "q3", Name: "once", KubernetesName: "once", ImageDigest: image, Command: []string{runtimeapifake.ProgramExit, "0"}})
	require.NoError(t, err)

	p, ref := processesOf(n, "pod"), session.ProcessRef{ID: "unasked", Container: "once"}
	p.Adopt(ref)
	output := func() error {
		_, err := p.Output(ctx, ref, 0, func(uint64, computerv1alpha1.Output, []byte) error { return nil })
		return err
	}
	assert.NotErrorIs(t, output(), session.ErrNoProcess, "the container may yet start")
	_, err = n.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: "pod", Name: "once"})
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.ErrorIs(c, output(), session.ErrNoProcess)
	}, 10*time.Second, 10*time.Millisecond)
}

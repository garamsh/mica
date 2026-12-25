package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	eventstypes "github.com/containerd/containerd/api/events"
	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/garamsh/mica/lib/shimapi/shimapifake"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/telemetry"
	"github.com/garamsh/mica/shim/internal/forward"
	"github.com/garamsh/mica/shim/internal/task"
)

// recorder is a Publisher that keeps what it was given.
type recorder struct {
	mu     sync.Mutex
	topics []string
	events []events.Event
}

func (r *recorder) Publish(_ context.Context, topic string, event events.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.topics = append(r.topics, topic)
	r.events = append(r.events, event)
	return nil
}

func (r *recorder) snapshot() ([]string, []events.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.topics...), append([]events.Event(nil), r.events...)
}

// options writes a handler configuration for handler that points at socket
// and answers the runtime options naming it, as containerd passes them.
func options(t *testing.T, handler, socket string) *anypb.Any {
	t.Helper()
	path := filepath.Join(t.TempDir(), handler+".json")
	data, err := json.Marshal(forward.Config{RuntimeHandler: handler, Socket: socket})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	any, err := typeurl.MarshalAnyToProto(&runtimeoptions.Options{ConfigPath: path})
	require.NoError(t, err)
	return any
}

func bundle(t *testing.T, annotations map[string]string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"ociVersion":  "1.2.0",
		"process":     map[string]any{"args": []string{"/pause"}},
		"annotations": annotations,
		"linux":       map[string]any{"cgroupsPath": "kubepods-pod1.slice:cri-containerd:pod-1"},
	})
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600))
	return dir
}

type harness struct {
	svc       *task.Service
	fake      *shimapifake.Fake
	events    *recorder
	socket    string
	shutdowns int
	mu        sync.Mutex
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{fake: shimapifake.New(), events: &recorder{}}
	h.socket = shimapifake.Serve(t, h.fake)
	tel, err := telemetry.NewTracing(t.Context(), task.ServiceName, "")
	require.NoError(t, err)
	h.svc = task.New(t.Context(), h.events, func() {
		h.mu.Lock()
		h.shutdowns++
		h.mu.Unlock()
	}, tel)
	return h
}

func (h *harness) create(t *testing.T, id string) string {
	t.Helper()
	dir := bundle(t, map[string]string{"io.kubernetes.cri.container-type": "sandbox", "io.kubernetes.cri.sandbox-id": id})
	_, err := h.svc.Create(t.Context(), &taskapi.CreateTaskRequest{
		ID:      id,
		Bundle:  dir,
		Rootfs:  []*types.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Stdout:  "/run/fifo/out",
		Options: options(t, "mica-light", h.socket),
	})
	require.NoError(t, err)
	return dir
}

func code(err error) codes.Code {
	return status.Code(err)
}

func TestCreate_ForwardsAndKeepsTheHandlerConfigInTheBundle(t *testing.T) {
	h := newHarness(t)
	dir := h.create(t, "pod-1")

	req, ok := h.fake.Created("pod-1")
	require.True(t, ok)
	assert.Equal(t, "mica-light", req.GetRuntimeHandler())
	assert.Equal(t, v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, req.GetKind())
	assert.Equal(t, "kubepods-pod1.slice:cri-containerd:pod-1", req.GetCgroupPath())
	assert.Equal(t, "/run/fifo/out", req.GetStdio().GetStdout())
	require.Len(t, req.GetRootfs(), 1)
	assert.Equal(t, []string{"ro"}, req.GetRootfs()[0].GetOptions())

	saved, err := forward.LoadConfig(filepath.Join(dir, task.BundleConfig))
	require.NoError(t, err)
	assert.Equal(t, forward.Config{RuntimeHandler: "mica-light", Socket: h.socket}, saved)

	topics, evs := h.events.snapshot()
	require.Equal(t, []string{"/tasks/create"}, topics)
	created := evs[0].(*eventstypes.TaskCreate)
	assert.Equal(t, "pod-1", created.GetContainerID())
	assert.Equal(t, dir, created.GetBundle())
	assert.Equal(t, "/run/fifo/out", created.GetIO().GetStdout())
}

func TestCreate_RefusesMissingOrOtherHandlerOptions(t *testing.T) {
	h := newHarness(t)
	dir := bundle(t, nil)
	_, err := h.svc.Create(t.Context(), &taskapi.CreateTaskRequest{ID: "a", Bundle: dir})
	assert.Equal(t, codes.InvalidArgument, code(err), "no options: %v", err)
	_, ok := h.fake.Created("a")
	assert.False(t, ok)

	empty, err := typeurl.MarshalAnyToProto(&runtimeoptions.Options{})
	require.NoError(t, err)
	_, err = h.svc.Create(t.Context(), &taskapi.CreateTaskRequest{ID: "a", Bundle: dir, Options: empty})
	assert.Equal(t, codes.InvalidArgument, code(err), "no ConfigPath: %v", err)

	// Control: the same create with the handler's options is accepted, and
	// a later one naming another handler is refused by this shim.
	h.create(t, "pod-1")
	_, err = h.svc.Create(t.Context(), &taskapi.CreateTaskRequest{ID: "b", Bundle: bundle(t, nil), Options: options(t, "mica-computer", h.socket)})
	assert.Equal(t, codes.InvalidArgument, code(err), "other handler: %v", err)
	_, ok = h.fake.Created("b")
	assert.False(t, ok)
}

func TestCreate_RefusesCheckpointRestore(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.Create(t.Context(), &taskapi.CreateTaskRequest{
		ID: "pod-1", Bundle: bundle(t, nil), Checkpoint: "/ckpt", Options: options(t, "mica-light", h.socket),
	})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, ok := h.fake.Created("pod-1")
	assert.False(t, ok)
}

func TestCalls_BeforeCreateAreNotFound(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	assert.Equal(t, codes.NotFound, code(err))
	_, err = h.svc.State(t.Context(), &taskapi.StateRequest{ID: "pod-1"})
	assert.Equal(t, codes.NotFound, code(err))
	resp, err := h.svc.Connect(t.Context(), &taskapi.ConnectRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, uint32(os.Getpid()), resp.GetShimPid())
	assert.Zero(t, resp.GetTaskPid())
}

func TestLifecycle_RaisesEventsAndExitOnKill(t *testing.T) {
	h := newHarness(t)
	h.create(t, "pod-1")

	start, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)
	require.NotZero(t, start.GetPid())

	st, err := h.svc.State(t.Context(), &taskapi.StateRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, tasktypes.Status_RUNNING, st.GetStatus())
	conn, err := h.svc.Connect(t.Context(), &taskapi.ConnectRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, start.GetPid(), conn.GetTaskPid())

	_, err = h.svc.Kill(t.Context(), &taskapi.KillRequest{ID: "pod-1", Signal: uint32(syscall.SIGTERM)})
	require.NoError(t, err)
	// ttrpc ends a call's context once it is answered.
	call, answered := context.WithCancel(t.Context())
	wait, err := h.svc.Wait(call, &taskapi.WaitRequest{ID: "pod-1"})
	answered()
	require.NoError(t, err)
	assert.Equal(t, uint32(128+syscall.SIGTERM), wait.GetExitStatus())

	// The exit event is raised by the watch Start began; wait for it.
	require.Eventually(t, func() bool {
		topics, _ := h.events.snapshot()
		return len(topics) == 3
	}, 5*time.Second, 10*time.Millisecond)
	topics, evs := h.events.snapshot()
	assert.Equal(t, []string{"/tasks/create", "/tasks/start", "/tasks/exit"}, topics)
	exit := evs[2].(*eventstypes.TaskExit)
	assert.Equal(t, "pod-1", exit.GetContainerID())
	assert.Equal(t, "pod-1", exit.GetID())
	assert.Equal(t, start.GetPid(), exit.GetPid())
	assert.Equal(t, uint32(128+syscall.SIGTERM), exit.GetExitStatus())

	st, err = h.svc.State(t.Context(), &taskapi.StateRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, tasktypes.Status_STOPPED, st.GetStatus())

	_, err = h.svc.Shutdown(t.Context(), &taskapi.ShutdownRequest{ID: "pod-1"})
	require.NoError(t, err)
	h.mu.Lock()
	assert.Zero(t, h.shutdowns, "a shim serving a container does not exit")
	h.mu.Unlock()

	del, err := h.svc.Delete(t.Context(), &taskapi.DeleteRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, uint32(128+syscall.SIGTERM), del.GetExitStatus())
	topics, _ = h.events.snapshot()
	assert.Equal(t, "/tasks/delete", topics[len(topics)-1])

	_, err = h.svc.Shutdown(t.Context(), &taskapi.ShutdownRequest{ID: "pod-1"})
	require.NoError(t, err)
	h.mu.Lock()
	assert.Equal(t, 1, h.shutdowns)
	h.mu.Unlock()
}

func TestExec_ForwardsProcessSpecAndRaisesExecEvents(t *testing.T) {
	h := newHarness(t)
	h.create(t, "pod-1")
	_, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)

	spec := []byte(`{"args":["/bin/sh"],"cwd":"/"}`)
	_, err = h.svc.Exec(t.Context(), &taskapi.ExecProcessRequest{
		ID: "pod-1", ExecID: "sh", Stdin: "/run/fifo/in", Terminal: true,
		Spec: &anypb.Any{TypeUrl: "types.containerd.io/opencontainers/runtime-spec/1/Process", Value: spec},
	})
	require.NoError(t, err)
	reg, ok := h.fake.Registered("pod-1", "sh")
	require.True(t, ok)
	assert.JSONEq(t, string(spec), string(reg.GetProcess()))
	assert.Equal(t, "/run/fifo/in", reg.GetStdio().GetStdin())
	assert.True(t, reg.GetStdio().GetTerminal())

	started, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1", ExecID: "sh"})
	require.NoError(t, err)
	topics, evs := h.events.snapshot()
	assert.Equal(t, []string{"/tasks/create", "/tasks/start", "/tasks/exec-added", "/tasks/exec-started"}, topics)
	assert.Equal(t, started.GetPid(), evs[3].(*eventstypes.TaskExecStarted).GetPid())
}

// containerd's writer of an exec's input is not broken while the node agent is
// away, as at its restart, and what it wrote is there for the next one; once the
// exec has ended the shim lets the FIFO go.
func TestExec_KeepsItsInputOpenUntilItEnds(t *testing.T) {
	h := newHarness(t)
	h.create(t, "pod-1")
	_, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	_, err = h.svc.Exec(t.Context(), &taskapi.ExecProcessRequest{ID: "pod-1", ExecID: "sh", Stdin: path, Spec: &anypb.Any{Value: []byte(`{"args":["/bin/sh"]}`)}})
	require.NoError(t, err)
	_, err = h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1", ExecID: "sh"})
	require.NoError(t, err)

	writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err, "the shim reads the input")
	defer writer.Close()
	_, err = writer.WriteString("while away")
	require.NoError(t, err)
	agent, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	got := make([]byte, 10)
	_, err = io.ReadFull(agent, got)
	require.NoError(t, err)
	assert.Equal(t, "while away", string(got))
	require.NoError(t, agent.Close())

	_, err = h.svc.Kill(t.Context(), &taskapi.KillRequest{ID: "pod-1", ExecID: "sh", Signal: 9})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := writer.WriteString("x")
		return errors.Is(err, syscall.EPIPE)
	}, 5*time.Second, 10*time.Millisecond)
}

// containerd reads no end of an exec's output while the exec runs, though the
// node agent closes its write end, as at its restart; once the exec has ended it
// does.
func TestExec_KeepsItsOutputOpenUntilItEnds(t *testing.T) {
	h := newHarness(t)
	h.create(t, "pod-1")
	_, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer reader.Close()
	_, err = h.svc.Exec(t.Context(), &taskapi.ExecProcessRequest{ID: "pod-1", ExecID: "sh", Stdout: path, Spec: &anypb.Any{Value: []byte(`{"args":["/bin/sh"]}`)}})
	require.NoError(t, err)
	_, err = h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1", ExecID: "sh"})
	require.NoError(t, err)

	agent, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	_, err = agent.WriteString("before")
	require.NoError(t, err)
	require.NoError(t, agent.Close())
	got := make([]byte, 6)
	_, err = io.ReadFull(reader, got)
	require.NoError(t, err)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = reader.Read(got)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "no end of the output while the exec runs")

	_, err = h.svc.Kill(t.Context(), &taskapi.KillRequest{ID: "pod-1", ExecID: "sh", Signal: 9})
	require.NoError(t, err)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = reader.Read(got)
	require.ErrorIs(t, err, io.EOF, "the end of the output once the exec has ended")
}

func TestUnsupportedCalls_AreUnimplemented(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	_, err := h.svc.Pids(ctx, &taskapi.PidsRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.Pause(ctx, &taskapi.PauseRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.Resume(ctx, &taskapi.ResumeRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.Checkpoint(ctx, &taskapi.CheckpointTaskRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.ResizePty(ctx, &taskapi.ResizePtyRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.CloseIO(ctx, &taskapi.CloseIORequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.Update(ctx, &taskapi.UpdateTaskRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
	_, err = h.svc.Stats(ctx, &taskapi.StatsRequest{ID: "a"})
	assert.Equal(t, codes.Unimplemented, code(err))
}

func TestErrors_CarryTheNodeAgentsCode(t *testing.T) {
	h := newHarness(t)
	h.create(t, "pod-1")
	_, err := h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "missing"})
	assert.Equal(t, codes.NotFound, code(err))
	_, err = h.svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)
	_, err = h.svc.Delete(t.Context(), &taskapi.DeleteRequest{ID: "pod-1"})
	assert.Equal(t, codes.FailedPrecondition, code(err), "a running process: %v", err)
}

// Shutdown runs the shim's shutdown outside the lock the service's calls take,
// so a shutdown that calls back into the service does not wait on Shutdown.
func TestShutdown_RunsTheShutdownOutsideTheServicesLock(t *testing.T) {
	tel, err := telemetry.NewTracing(t.Context(), task.ServiceName, "")
	require.NoError(t, err)
	var svc *task.Service
	connected := make(chan error, 1)
	svc = task.New(t.Context(), &recorder{}, func() {
		_, err := svc.Connect(t.Context(), &taskapi.ConnectRequest{ID: "pod-1"})
		connected <- err
	}, tel)

	done := make(chan error, 1)
	go func() {
		_, err := svc.Shutdown(t.Context(), &taskapi.ShutdownRequest{ID: "pod-1"})
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown waits on the call its shutdown makes")
	}
	require.NoError(t, <-connected)
}

// agent serves fake on a socket of its own, which stop closes and serve opens
// again, as the node agent's restart does, the fake keeping what it holds as
// the node agent's records do.
type agent struct {
	fake   *shimapifake.Fake
	socket string
	srv    *grpc.Server
}

func newAgent(t *testing.T) *agent {
	t.Helper()
	// A Unix socket path is at most 107 bytes, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "shimapi")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	a := &agent{fake: shimapifake.New(), socket: filepath.Join(dir, "shim.sock")}
	a.serve(t)
	t.Cleanup(func() { a.srv.Stop() })
	return a
}

func (a *agent) serve(t *testing.T) {
	t.Helper()
	lis, err := net.Listen("unix", a.socket)
	require.NoError(t, err)
	a.srv = grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(a.srv, a.fake)
	go func() { _ = a.srv.Serve(lis) }()
}

// stop ends the node agent as mica-node's does: a graceful stop, which the Wait
// in flight outlasts, and then the end of the process.
func (a *agent) stop() {
	go a.srv.GracefulStop()
	time.Sleep(50 * time.Millisecond)
	a.srv.Stop()
}

// A node agent's restart is not the end of the processes it holds, so the
// shim's Wait asks again while it is away and answers only the exit it then
// gives: containerd takes a failed Wait for the exit and deletes the task with
// a kill, which ended every Pod's VM at the restart of mica-node.
func TestWait_OutlastsTheNodeAgentsRestart(t *testing.T) {
	a := newAgent(t)
	events := &recorder{}
	tel, err := telemetry.NewTracing(t.Context(), task.ServiceName, "")
	require.NoError(t, err)
	svc := task.New(t.Context(), events, func() {}, tel)
	_, err = svc.Create(t.Context(), &taskapi.CreateTaskRequest{
		ID:      "pod-1",
		Bundle:  bundle(t, map[string]string{"io.kubernetes.cri.container-type": "sandbox", "io.kubernetes.cri.sandbox-id": "pod-1"}),
		Rootfs:  []*types.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Options: options(t, "mica-light", a.socket),
	})
	require.NoError(t, err)
	_, err = svc.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)

	type answer struct {
		resp *taskapi.WaitResponse
		err  error
	}
	waited := make(chan answer, 1)
	go func() {
		resp, err := svc.Wait(t.Context(), &taskapi.WaitRequest{ID: "pod-1"})
		waited <- answer{resp, err}
	}()
	// The Wait reaches the node agent before it stops.
	require.Eventually(t, func() bool {
		st, err := svc.State(t.Context(), &taskapi.StateRequest{ID: "pod-1"})
		return err == nil && st.GetStatus() == tasktypes.Status_RUNNING
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	a.stop()
	select {
	case got := <-waited:
		t.Fatalf("Wait answered while the node agent was away: %v, %v", got.resp, got.err)
	case <-time.After(2500 * time.Millisecond):
	}
	a.serve(t)
	select {
	case got := <-waited:
		t.Fatalf("Wait answered a process the node agent still runs: %v, %v", got.resp, got.err)
	case <-time.After(1500 * time.Millisecond):
	}
	topics, _ := events.snapshot()
	assert.NotContains(t, topics, "/tasks/exit", "nor was the process's exit raised")

	_, err = svc.Kill(t.Context(), &taskapi.KillRequest{ID: "pod-1", Signal: uint32(syscall.SIGTERM)})
	require.NoError(t, err)
	select {
	case got := <-waited:
		require.NoError(t, got.err)
		assert.Equal(t, uint32(128+syscall.SIGTERM), got.resp.GetExitStatus(), "the exit Wait answers is the one the node agent gives")
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not answer the exit once the node agent was back")
	}
}

// A Wait the caller gives up while the node agent is away answers that, and
// one of a process the node agent does not hold answers NotFound at once.
func TestWait_AnswersTheCallersEndAndTheNodeAgentsAnswer(t *testing.T) {
	a := newAgent(t)
	tel, err := telemetry.NewTracing(t.Context(), task.ServiceName, "")
	require.NoError(t, err)
	svc := task.New(t.Context(), &recorder{}, func() {}, tel)
	_, err = svc.Create(t.Context(), &taskapi.CreateTaskRequest{
		ID:      "pod-1",
		Bundle:  bundle(t, map[string]string{"io.kubernetes.cri.container-type": "sandbox", "io.kubernetes.cri.sandbox-id": "pod-1"}),
		Rootfs:  []*types.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Options: options(t, "mica-light", a.socket),
	})
	require.NoError(t, err)

	_, err = svc.Wait(t.Context(), &taskapi.WaitRequest{ID: "missing"})
	assert.Equal(t, codes.NotFound, code(err))

	a.stop()
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	_, err = svc.Wait(ctx, &taskapi.WaitRequest{ID: "pod-1"})
	assert.Equal(t, codes.DeadlineExceeded, code(err))
}

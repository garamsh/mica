package task_test

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/garamsh/mica/lib/shimapi/shimapifake"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/telemetry"
	"github.com/garamsh/mica/shim/internal/task"
)

// lateWait is a node agent whose answer to a Wait on an exec arrives only once
// release is closed.
type lateWait struct {
	*shimapifake.Fake
	// asked is given each exec's Wait as it arrives, and ended as the exec has
	// ended under it.
	asked   chan struct{}
	ended   chan struct{}
	release chan struct{}
}

func (l *lateWait) Wait(ctx context.Context, req *v1alpha1.WaitRequest) (*v1alpha1.WaitResponse, error) {
	if req.GetExecId() != "" {
		l.asked <- struct{}{}
	}
	resp, err := l.Fake.Wait(ctx, req)
	if req.GetExecId() != "" {
		l.ended <- struct{}{}
		select {
		case <-l.release:
		case <-ctx.Done():
		}
	}
	return resp, err
}

type exitAnswer struct {
	status uint32
	err    error
}

// ended is a shim served over ttrpc whose container has ended while a client
// waits on an exec of it.
type ended struct {
	client *ttrpc.Client
	tasks  taskapi.TTRPCTaskService
	// waited is given the answer to the client's Wait.
	waited    <-chan exitAnswer
	events    *recorder
	shutdowns *atomic.Int32
}

// endWithAWaitedExec serves the shim over ttrpc before agent and ends a
// container whose exec a client waits on.
func endWithAWaitedExec(t *testing.T, agent *lateWait) ended {
	t.Helper()
	dir := t.TempDir()
	lis, err := net.Listen("unix", filepath.Join(dir, "agent"))
	require.NoError(t, err)
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, agent)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	tel, err := telemetry.NewTracing(t.Context(), task.ServiceName, "")
	require.NoError(t, err)
	events, shutdowns := &recorder{}, &atomic.Int32{}
	svc := task.New(t.Context(), events, func() { shutdowns.Add(1) }, tel)
	server, err := ttrpc.NewServer(ttrpc.WithUnaryServerInterceptor(svc.UnaryServerInterceptor()))
	require.NoError(t, err)
	require.NoError(t, svc.RegisterTTRPC(server))
	shim, err := net.Listen("unix", filepath.Join(dir, "shim"))
	require.NoError(t, err)
	go func() { _ = server.Serve(t.Context(), shim) }()
	t.Cleanup(func() { _ = server.Close() })
	conn, err := net.Dial("unix", filepath.Join(dir, "shim"))
	require.NoError(t, err)
	client := ttrpc.NewClient(conn)
	t.Cleanup(func() { _ = client.Close() })
	tasks := taskapi.NewTTRPCTaskClient(client)

	_, err = tasks.Create(t.Context(), &taskapi.CreateTaskRequest{
		ID:      "pod-1",
		Bundle:  bundle(t, map[string]string{"io.kubernetes.cri.container-type": "sandbox", "io.kubernetes.cri.sandbox-id": "pod-1"}),
		Rootfs:  []*types.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Options: options(t, "mica-light", filepath.Join(dir, "agent")),
	})
	require.NoError(t, err)
	_, err = tasks.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1"})
	require.NoError(t, err)
	_, err = tasks.Exec(t.Context(), &taskapi.ExecProcessRequest{ID: "pod-1", ExecID: "sh", Spec: &anypb.Any{Value: []byte(`{"args":["/bin/sh"]}`)}})
	require.NoError(t, err)
	_, err = tasks.Start(t.Context(), &taskapi.StartRequest{ID: "pod-1", ExecID: "sh"})
	require.NoError(t, err)

	waited := make(chan exitAnswer, 1)
	go func() {
		resp, err := tasks.Wait(t.Context(), &taskapi.WaitRequest{ID: "pod-1", ExecID: "sh"})
		waited <- exitAnswer{resp.GetExitStatus(), err}
	}()
	// The client's Wait and the one of the shim's own watch.
	for range 2 {
		<-agent.asked
	}
	_, err = tasks.Kill(t.Context(), &taskapi.KillRequest{ID: "pod-1", Signal: uint32(syscall.SIGKILL), All: true})
	require.NoError(t, err)
	// A Delete before this would leave a Wait no exec to find.
	for range 2 {
		<-agent.ended
	}
	return ended{client: client, tasks: tasks, waited: waited, events: events, shutdowns: shutdowns}
}

func newLateWait() *lateWait {
	return &lateWait{Fake: shimapifake.New(), asked: make(chan struct{}, 2), ended: make(chan struct{}, 2), release: make(chan struct{})}
}

// containerd closes a container's connection once its Delete is answered, so a
// Wait on an exec of it that has no answer by then ends with "ttrpc: closed"
// in place of the exec's status.
func TestDelete_IsAnsweredAfterTheWaitsOnTheContainersExecs(t *testing.T) {
	agent := newLateWait()
	pod := endWithAWaitedExec(t, agent)

	time.AfterFunc(200*time.Millisecond, func() { close(agent.release) })
	_, err := pod.tasks.Delete(t.Context(), &taskapi.DeleteRequest{ID: "pod-1"})
	require.NoError(t, err)
	require.NoError(t, pod.client.Close())

	got := <-pod.waited
	require.NoError(t, got.err)
	assert.Equal(t, uint32(128+syscall.SIGKILL), got.status)
}

// A Wait that never ends holds a Delete up for a bounded time only.
func TestDelete_IsAnsweredThoughAWaitNeverIs(t *testing.T) {
	agent := newLateWait()
	pod := endWithAWaitedExec(t, agent)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resp, err := pod.tasks.Delete(ctx, &taskapi.DeleteRequest{ID: "pod-1"})
	require.NoError(t, err, "within the 10 s containerd gives the end of a container")
	assert.Equal(t, uint32(128+syscall.SIGKILL), resp.GetExitStatus())
	select {
	case got := <-pod.waited:
		t.Fatalf("the setup: the Wait was answered: %v", got)
	default:
	}
}

// containerd takes NotFound for a deleted container and closes the connection
// as after any other answer.
func TestDelete_OfAContainerTheNodeAgentLacksIsAnsweredAfterTheWaits(t *testing.T) {
	agent := newLateWait()
	pod := endWithAWaitedExec(t, agent)
	_, err := agent.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-1"})
	require.NoError(t, err)

	time.AfterFunc(200*time.Millisecond, func() { close(agent.release) })
	_, err = pod.tasks.Delete(t.Context(), &taskapi.DeleteRequest{ID: "pod-1"})
	require.Equal(t, codes.NotFound, code(err), "%v", err)
	require.NoError(t, pod.client.Close())

	got := <-pod.waited
	require.NoError(t, got.err)
	assert.Equal(t, uint32(128+syscall.SIGKILL), got.status)
}

// containerd keeps the connection after an exec's Delete, so nothing holds it.
func TestDelete_OfAnExecDoesNotWaitForTheWaits(t *testing.T) {
	agent := newLateWait()
	pod := endWithAWaitedExec(t, agent)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := pod.tasks.Delete(ctx, &taskapi.DeleteRequest{ID: "pod-1", ExecID: "sh"})
	require.NoError(t, err)
}

// A Shutdown for another container of the Pod leaves a held Delete its answer.
func TestShutdown_DoesNotEndAShimThatHoldsADelete(t *testing.T) {
	agent := newLateWait()
	pod := endWithAWaitedExec(t, agent)
	deleted := make(chan error, 1)
	go func() {
		_, err := pod.tasks.Delete(t.Context(), &taskapi.DeleteRequest{ID: "pod-1"})
		deleted <- err
	}()
	require.Eventually(t, func() bool {
		topics, _ := pod.events.snapshot()
		return slices.Contains(topics, "/tasks/delete")
	}, 5*time.Second, time.Millisecond, "the node agent has answered the Delete")

	_, err := pod.tasks.Shutdown(t.Context(), &taskapi.ShutdownRequest{ID: "other"})
	require.NoError(t, err)
	assert.Zero(t, pod.shutdowns.Load())

	close(agent.release)
	require.NoError(t, <-deleted)
	require.NoError(t, (<-pod.waited).err)
	_, err = pod.tasks.Shutdown(t.Context(), &taskapi.ShutdownRequest{ID: "pod-1"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), pod.shutdowns.Load(), "control: the shim ends once the Delete is answered")
}

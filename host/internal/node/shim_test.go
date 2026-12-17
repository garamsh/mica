package node

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi/shimapitest"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

const (
	testHandler = "mvmd-light"
	testDigest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testSpec    = `{"process":{"args":["/bin/agent","--serve"],"env":["PATH=/usr/bin","HOME=/root"],"cwd":"/work","user":{"uid":1000,"gid":1000}},` +
		`"annotations":{"io.kubernetes.cri.image-name":"registry.example/ws/base:1@` + testDigest + `",` +
		`"io.kubernetes.cri.sandbox-namespace":"team-a","io.kubernetes.cri.sandbox-name":"ws-1","io.kubernetes.cri.sandbox-uid":"uid-1"}}`
	sleepProcess = `{"args":["sleep","infinity"],"env":["A=1"],"cwd":"/","user":{"uid":0,"gid":0}}`
)

// serveShim serves a Shim over the fake runtime on a Unix socket and answers
// the socket's path and the Shim.
func serveShim(t *testing.T, statePath string, rt *fakeRuntime, client v1alpha2.RuntimeServiceClient) (string, *Shim) {
	t.Helper()
	shim, err := NewShim(statePath, Runtimes{testHandler: client}, slog.New(slog.DiscardHandler), 10*time.Millisecond)
	require.NoError(t, err)
	dir, err := os.MkdirTemp("", "node")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "shim.sock")
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, shim)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		shim.Close()
	})
	return path, shim
}

func shimClient(t *testing.T, path string) v1alpha1.ShimServiceClient {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return v1alpha1.NewShimServiceClient(conn)
}

// TestConformance runs the shim API's conformance suite against the node
// agent but for its Exec scenario, which execs in a sandbox: a sandbox here
// runs no process of its own, and TestExecInContainer checks the same steps in
// the Pod's container.
func TestConformance(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	c := shimapitest.Config{
		Socket:         path,
		Bundle:         func(t *testing.T) string { return t.TempDir() },
		RuntimeHandler: testHandler,
		Spec:           []byte(testSpec),
		Process:        []byte(sleepProcess),
	}
	t.Run("Info", func(t *testing.T) { shimapitest.Info(t, c) })
	t.Run("Lifecycle", func(t *testing.T) { shimapitest.Lifecycle(t, c) })
	t.Run("KillAll", func(t *testing.T) { shimapitest.KillAll(t, c) })
	t.Run("Refusals", func(t *testing.T) { shimapitest.Refusals(t, c) })
	t.Run("Invalid", func(t *testing.T) { shimapitest.Invalid(t, c) })
}

// startPod creates and starts the sandbox and its container id.
func startPod(t *testing.T, api v1alpha1.ShimServiceClient, sandbox, id string) {
	t.Helper()
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: sandbox, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: sandbox})
	require.NoError(t, err)
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: id, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
}

func TestCreateMakesTheVMFromTheSpec(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")

	require.Len(t, rt.pulled, 1)
	assert.Equal(t, "registry.example/ws/base", rt.pulled[0].GetRepository(), "the tag is dropped, the digest names the image")
	assert.Equal(t, testDigest, rt.pulled[0].GetDigest())
	req := rt.created["ctr-1"]
	require.NotNil(t, req)
	assert.Equal(t, testDigest, req.GetImageDigest())
	assert.Equal(t, []string{"/bin/agent", "--serve"}, req.GetCommand())
	assert.Equal(t, "1000:1000", req.GetUser())
	assert.Equal(t, "/work", req.GetWorkingDir())
	assert.Equal(t, []*v1alpha2.EnvVar{{Name: "HOME", Value: "/root"}, {Name: "PATH", Value: "/usr/bin"}}, req.GetEnv())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"))

	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "ctr-2", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a Pod runs one container: %v", err)
}

func TestCreateRefusals(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-x", SandboxId: "pod-x", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: "mvmd-computer", Spec: []byte(testSpec)})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a handler the node does not serve: %v", err)

	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	byTag := `{"process":{"args":["/bin/agent"]},"annotations":{"io.kubernetes.cri.image-name":"registry.example/ws/base:1"}}`
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(byTag)})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "an image by tag: %v", err)
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a refused create holds nothing")
	assert.Empty(t, rt.created)
}

func TestExecInContainer(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	startPod(t, api, "pod-1", "ctr-1")

	out := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, os.WriteFile(out, nil, 0o600))
	_, err := api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(`{"args":["echo","hello"],"user":{"uid":0,"gid":0}}`), Stdio: &v1alpha1.Stdio{Stdout: out}})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	waited := waitFor(t, api, "ctr-1", "e1")
	assert.Equal(t, uint32(0), waited.GetExit().GetStatus())
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))

	_, err = api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e2", Process: []byte(sleepProcess)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e2"})
	require.NoError(t, err)
	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "ctr-1", ExecId: "e2", Signal: 15})
	require.NoError(t, err)
	assert.Equal(t, uint32(143), waitFor(t, api, "ctr-1", "e2").GetExit().GetStatus())
	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "the container outlives its exec")
}

func waitFor(t *testing.T, api v1alpha1.ShimServiceClient, containerID, execID string) *v1alpha1.WaitResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	waited, err := api.Wait(ctx, &v1alpha1.WaitRequest{ContainerId: containerID, ExecId: execID})
	require.NoError(t, err)
	return waited
}

func TestSleepingVMIsRunningAndExecWakesIt(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	startPod(t, api, "pod-1", "ctr-1")
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)

	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus())

	_, err = api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(`{"args":["echo","hi"]}`)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"))
	assert.Contains(t, rt.callsMade(), "ResumeMachine ctr-1")
	waitFor(t, api, "ctr-1", "e1")
}

func TestVMThatStopsByItselfEndsTheContainer(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_FAULTED)
	assert.Equal(t, uint32(exitVMFaulted), waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
}

// TestVMOutlivesTheNodeAgent stops the node agent with a Pod running and
// starts it again on the same state file: the VM was never stopped, and the
// new node agent answers, kills and deletes it as the first would have.
func TestVMOutlivesTheNodeAgent(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")

	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	before, err := api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	firstShim.Close()

	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"), "the VM runs on without the node agent")
	assert.NotContains(t, rt.callsMade(), "StopMachine ctr-1")

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	after, err := api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, after.GetStatus())
	assert.Equal(t, before.GetPid(), after.GetPid())

	_, err = api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	assert.Equal(t, uint32(137), waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Contains(t, rt.callsMade(), "DeleteMachine ctr-1")
}

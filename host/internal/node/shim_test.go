package node

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/shimapitest"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

const (
	testHandler = "mica-light"
	testDigest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testSpec    = `{"process":{"args":["/bin/agent","--serve"],"env":["PATH=/usr/bin","HOME=/root"],"cwd":"/work","user":{"uid":1000,"gid":1000,"additionalGids":[0,1000,2000]}},` +
		`"linux":` + kubeletResources + `,` +
		`"annotations":{"io.kubernetes.cri.image-name":"registry.example/ws/base:1@` + testDigest + `",` +
		`"io.kubernetes.cri.container-name":"ws","io.kubernetes.cri.sandbox-namespace":"team-a","io.kubernetes.cri.sandbox-name":"ws-1","io.kubernetes.cri.sandbox-uid":"uid-1"}}`
	// kubeletResources is the linux object containerd v2.2.6's CRI plugin
	// writes into a container's spec (internal/cri/opts WithResources) for a
	// container whose requests and limits are cpu 1 and memory 1Gi: the
	// kubelet sends shares from the request, quota and period from the limit.
	kubeletResources = `{"resources":{"devices":[{"allow":false,"access":"rwm"}],` +
		`"memory":{"limit":1073741824,"swap":1073741824},"cpu":{"shares":1024,"quota":100000,"period":100000}}}`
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
// agent.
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
	shimapitest.Run(t, c)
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
	machine := rt.created["pod-1"]
	require.NotNil(t, machine)
	assert.NotNil(t, machine.GetPod(), "the Machine is the Pod's form")
	assert.Equal(t, uint32(1), machine.GetResources().GetCpuCount(), "the CPU limit of 1")
	assert.Equal(t, uint64(1<<30), machine.GetResources().GetMemoryBytes(), "the memory limit of 1Gi")
	assert.Equal(t, DefaultMachineDefaults.RootDiskBytes, machine.GetRootDiskBytes(), "no Pod reader is set")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"))
	req := rt.ctrRequest("pod-1", "ctr-1")
	require.NotNil(t, req)
	assert.Equal(t, testDigest, req.GetImageDigest())
	assert.Equal(t, []string{"/bin/agent", "--serve"}, append(req.GetCommand(), req.GetArgs()...))
	assert.Equal(t, "1000:1000", req.GetUser())
	assert.Equal(t, []uint32{0, 1000, 2000}, req.GetAdditionalGids(), "the groups containerd made of the Pod, and no other")
	assert.Equal(t, "/work", req.GetWorkingDir())
	assert.Equal(t, []*v1alpha2.EnvVar{{Name: "HOME", Value: "/root"}, {Name: "PATH", Value: "/usr/bin"}}, req.GetEnv())

	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "ctr-2", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "a Pod's container of a name is made once: %v", err)
}

// A micad before the additional groups drops them, and the container is made
// without: the log says so, and says nothing to one that takes them.
func TestCreateSaysWhenAContainerRunsWithoutItsAdditionalGroups(t *testing.T) {
	for release, warned := range map[uint32]bool{additionalGroupsRelease - 1: true, additionalGroupsRelease: false} {
		rt := newFakeRuntime()
		rt.release = release
		path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		var logged bytes.Buffer
		shim.log = slog.New(slog.NewTextHandler(&logged, nil))

		startPod(t, shimClient(t, path), "pod-1", "ctr-1")

		require.NotNil(t, rt.ctrRequest("pod-1", "ctr-1"), "the container is made either way")
		assert.Equal(t, warned, strings.Contains(logged.String(), "without its additional groups"), "release %d", release)
	}
}

func TestCreateRefusals(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-x", SandboxId: "pod-x", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: "mica-computer", Spec: []byte(testSpec)})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a handler the node does not serve: %v", err)

	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	byTag := `{"process":{"args":["/bin/agent"]},"annotations":{"io.kubernetes.cri.image-name":"registry.example/ws/base:1"}}`
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(byTag)})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "an image by tag: %v", err)
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a refused create holds nothing")
	assert.Empty(t, rt.ctrs["pod-1"], "no container was made")
}

func TestExecInContainer(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	startPod(t, api, "pod-1", "ctr-1")

	out := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, os.WriteFile(out, nil, 0o600))
	_, err := api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(`{"args":["echo","hello"],"user":{"uid":0,"gid":0,"additionalGids":[0,2000]}}`), Stdio: &v1alpha1.Stdio{Stdout: out}})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	waited := waitFor(t, api, "ctr-1", "e1")
	assert.Equal(t, uint32(0), waited.GetExit().GetStatus())
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))
	rt.mu.Lock()
	var sent [][]uint32
	for _, e := range rt.execs {
		sent = append(sent, e.req.GetAdditionalGids())
	}
	rt.mu.Unlock()
	assert.Equal(t, [][]uint32{{0, 2000}}, sent, "an exec has the groups of its process")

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
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)

	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus())

	_, err = api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(`{"args":["echo","hi"]}`)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"))
	assert.Contains(t, rt.callsMade(), "ResumeMachine pod-1")
	waitFor(t, api, "ctr-1", "e1")
}

func TestVMThatStopsByItselfEndsTheContainer(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_FAULTED)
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

	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "the VM runs on without the node agent")
	assert.NotContains(t, rt.callsMade(), "StopMachine pod-1")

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
	assert.Contains(t, rt.callsMade(), "DeleteContainer pod-1 ctr-1")
	_, err = api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, api, "pod-1", "")
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	assert.Contains(t, rt.callsMade(), "DeleteMachine pod-1")
}

// startContainerWith creates the sandbox pod-1 and its container ctr-1 with
// the stdio and cgroup given, and starts both.
func startContainerWith(t *testing.T, api v1alpha1.ShimServiceClient, stdio *v1alpha1.Stdio, cgroup string) {
	t.Helper()
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec), CgroupPath: cgroup})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec), Stdio: stdio})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
}

// The container's own output is its VM's entrypoint's, written to its stdout
// path before its exit, and its exit is the entrypoint's exit code or 128 plus
// the signal that ended it.
func TestContainerOutputAndExitAreItsEntrypoints(t *testing.T) {
	for name, c := range map[string]struct {
		end  *v1alpha2.ExecRecord
		want uint32
	}{
		"exit code":   {&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3}, 3},
		"exit 0":      {&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED}, 0},
		"signal":      {&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, TermSignal: 15}, 143},
		"not started": {&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: "no such file"}, exitNotStarted},
		"agent ended": {&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT, Reason: "the Guest Agent ended"}, exitVMFaulted},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
			api := shimClient(t, path)
			out := filepath.Join(t.TempDir(), "stdout")
			require.NoError(t, os.WriteFile(out, nil, 0o600))
			startContainerWith(t, api, &v1alpha1.Stdio{Stdout: out}, "")

			rt.endEntrypoint("pod-1", "hello\n", c.end)
			assert.Equal(t, c.want, waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
			got, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, "hello\n", string(got), "the output is in the stdout path when the exit is answered")
		})
	}
}

// A container has an input when containerd names a path for one.
func TestContainerHasTheInputContainerdGivesIt(t *testing.T) {
	for stdin, want := range map[string]bool{"/run/fifo/in": true, "": false} {
		rt := newFakeRuntime()
		path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		startContainerWith(t, shimClient(t, path), &v1alpha1.Stdio{Stdin: stdin}, "")
		assert.Equal(t, want, rt.container("pod-1", "ctr-1").req.GetStdin(), "the path %q", stdin)
	}
}

// A VM seen stopped with no entrypoint end, as when it was killed, is not
// answered as a success.
func TestAVMStoppedWithNoEntrypointEndIsNotASuccess(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	assert.Equal(t, uint32(exitVMFaulted), waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
}

// The Pod's cgroup is the VM's, sent to the Machine at its creation.
func TestCreatePassesThePodsCgroup(t *testing.T) {
	const cgroup = "kubepods-pod1.slice:cri-containerd:pod-1"
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startContainerWith(t, api, nil, cgroup)
	req := rt.created["pod-1"]
	require.NotNil(t, req)
	assert.Equal(t, cgroup, req.GetCgroup())
}

// The grace is the kubelet's: a SIGTERM is only delivered, so that each of a
// Pod's containers gets its own at once, and the SIGKILL ends one that ignored
// it.
func TestAContainerThatIgnoresSIGTERMDelaysNoOtherAndEndsAtSIGKILL(t *testing.T) {
	rt := newFakeRuntime()
	rt.set(func() { rt.ignoresTerm = map[string]bool{"ctr-1": true} })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	startPod(t, api, "pod-1", "ctr-1")
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-2", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(strings.ReplaceAll(testSpec, `"ws"`, `"side"`))})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)

	for _, id := range []string{"ctr-1", "ctr-2"} {
		_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: sigTerm})
		require.NoError(t, err)
	}
	assert.Equal(t, uint32(signalExitOffset+sigTerm), waitFor(t, api, "ctr-2", "").GetExit().GetStatus(), "the other container got its SIGTERM")
	assert.False(t, slices.ContainsFunc(rt.callsMade(), func(c string) bool { return strings.HasPrefix(c, "StopContainer ") }), "nothing holds the Machine")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: sigKill})
	require.NoError(t, err)
	assert.Equal(t, uint32(exitCutShort), waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
}

package node

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// openReader opens a new FIFO's read end without waiting for its writer.
func openReader(t *testing.T) (string, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	return path, r
}

// awaitRelay waits until a writer holds the FIFO r reads: a read of an empty
// FIFO answers EAGAIN only then.
func awaitRelay(t *testing.T, r *os.File) {
	t.Helper()
	raw, err := r.SyscallConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var readErr error
		require.NoError(t, raw.Control(func(fd uintptr) { _, readErr = unix.Read(int(fd), make([]byte, 1)) }))
		return errors.Is(readErr, unix.EAGAIN)
	}, 5*time.Second, 10*time.Millisecond)
}

// startExec starts an exec e1 of ctr-1 that runs until it is ended, with its
// stdout at path, and answers its id on the runtime.
func startExec(t *testing.T, api v1alpha1.ShimServiceClient, shim *Shim, path string) string {
	t.Helper()
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess), Stdio: &v1alpha1.Stdio{Stdout: path}})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	shim.mu.Lock()
	defer shim.mu.Unlock()
	return shim.recs.Containers["ctr-1"].Execs["e1"].RuntimeExecID
}

// exitExec ends an exec on the runtime with output and exit code 3.
func (f *fakeRuntime) exitExec(id, output string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.execs[id]
	e.output = []byte(output)
	e.finish(&v1alpha2.ExecRecord{ExecId: id, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3})
}

func killAndDelete(t *testing.T, api v1alpha1.ShimServiceClient) {
	t.Helper()
	_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, api, "ctr-1", "")
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
}

// An exec whose reader leaves before its output is read still ends with its own
// exit, and its container is deleted.
func TestAnExecWhoseReaderLeftEndsWithItsExit(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	fifo, r := openReader(t)
	id := startExec(t, api, shim, fifo)
	awaitRelay(t, r)

	require.NoError(t, r.Close())
	rt.exitExec(id, "unread\n")

	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	shim.mu.Lock()
	assert.Equal(t, uint64(7), shim.recs.Containers["ctr-1"].Execs["e1"].Relayed, "the output was read to its end")
	shim.mu.Unlock()
	killAndDelete(t, api)
}

// A node agent started again ends an exec whose FIFO nobody reads any more.
func TestARestartedNodeAgentEndsAnExecWithNoReader(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	fifo, r := openReader(t)
	id := startExec(t, api, firstShim, fifo)
	awaitRelay(t, r)
	firstShim.Close()
	require.NoError(t, r.Close())
	rt.exitExec(id, "unread\n")

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	killAndDelete(t, api)
}

// An exec whose reader opens its FIFO after the start gets all its output.
func TestAnExecReaderThatOpensLateGetsAllOutput(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	fifo := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	rt.exitExec(startExec(t, api, shim, fifo), "late\n")
	time.Sleep(4 * readerPoll)

	got, err := os.ReadFile(fifo)
	require.NoError(t, err)
	assert.Equal(t, "late\n", string(got))
	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}

// A VM that ends with an exec running, which the runtime answers no record of,
// ends the exec, and a Delete of the container made at once is not refused.
func TestAVMsEndEndsItsRunningExecs(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	startExec(t, api, shim, "")

	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_FAULTED)
	waitFor(t, api, "ctr-1", "")
	waited := make(chan *v1alpha1.WaitResponse, 1)
	go func() {
		resp, _ := api.Wait(t.Context(), &v1alpha1.WaitRequest{ContainerId: "ctr-1", ExecId: "e1"})
		waited <- resp
	}()
	_, err := api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, uint32(exitCutShort), (<-waited).GetExit().GetStatus())
}

// An exec the records hold running of a container they hold ended, as a node
// agent stopped within the grace leaves it, ends after a restart.
func TestARestartedNodeAgentEndsTheExecsOfAnEndedContainer(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	startExec(t, api, firstShim, "")
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_FAULTED)
	waitFor(t, api, "ctr-1", "")
	firstShim.Close()

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	assert.Equal(t, uint32(exitCutShort), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}

// An exec the runtime does not hold ends as cut short.
func TestAnExecTheRuntimeDoesNotHoldEnds(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	id := startExec(t, api, firstShim, "")
	firstShim.Close()
	rt.mu.Lock()
	delete(rt.execs, id)
	rt.mu.Unlock()

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	assert.Equal(t, uint32(exitCutShort), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}

// An exec whose output the runtime no longer holds from where the relay stopped
// is read on from the earliest it holds, to its exit.
func TestAnExecWhoseOutputWasDroppedEndsWithItsExit(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	id := startExec(t, api, firstShim, "")
	firstShim.Close()
	rt.mu.Lock()
	rt.outputGone = map[string]uint64{id: 2}
	rt.mu.Unlock()
	rt.exitExec(id, "gone\n")

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}

// A container that ends while its exec starts leaves no exec running.
func TestAnExecStartedAsItsContainerEndsIsRefused(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	rt.onExec = func(string) {
		_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
		assert.NoError(t, err)
		waitFor(t, api, "ctr-1", "")
	}
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess)})
	require.NoError(t, err)

	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
}

// A node agent started again with a container's FIFO unread closes without
// waiting for a reader.
func TestAContainersUnreadFIFODoesNotHoldTheNodeAgent(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	fifo, r := openReader(t)
	startContainerWith(t, api, &v1alpha1.Stdio{Stdout: fifo}, "")
	awaitRelay(t, r)
	firstShim.Close()
	require.NoError(t, r.Close())

	_, second := serveShim(t, statePath, rt, client)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		second.Close()
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the node agent still waits for a reader of the container's FIFO")
	}
}

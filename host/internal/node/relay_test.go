package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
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

// readFIFO reads a new FIFO as containerd does: from its writer's open to the
// first end of input, after which the reader is gone.
func readFIFO(t *testing.T, path string) <-chan string {
	t.Helper()
	read := make(chan string, 1)
	go func() {
		data, err := os.ReadFile(path)
		assert.NoError(t, err)
		read <- string(data)
	}()
	return read
}

func newFIFO(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	return path
}

func received(t *testing.T, read <-chan string) string {
	t.Helper()
	select {
	case got := <-read:
		return got
	case <-time.After(20 * time.Second):
		t.Fatal("the FIFO's writer never closed it")
		return ""
	}
}

// Output the runtime no longer holds is skipped without closing the FIFO, so
// its reader gets what follows.
func TestExpiredOutputKeepsTheFIFOOpen(t *testing.T) {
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
	rt.mu.Lock()
	rt.outputGone = map[string]uint64{id: 2}
	rt.mu.Unlock()
	rt.exitExec(id, "gone\n")
	// The second read comes after the reader could see an end of the first.
	rt.onExecRead = func(string) error {
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	read := readFIFO(t, fifo)

	serveShim(t, statePath, rt, client)
	assert.Equal(t, "ne\n", received(t, read))
}

// An exec's output read that fails, as of a paused VM, is retried to the exec's
// exit, and its reader gets all of it.
func TestAFailedReadOfAnExecsOutputIsRetried(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	failures := []error{
		v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine not running"),
		status.Error(codes.Internal, "a failure of the runtime"),
		v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine not running"),
	}
	rt.onExecRead = func(string) error {
		if len(failures) == 0 {
			return nil
		}
		err := failures[0]
		failures = failures[1:]
		return err
	}
	fifo := newFIFO(t)
	read := readFIFO(t, fifo)
	rt.exitExec(startExec(t, api, shim, fifo), "paused\n")

	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	assert.Equal(t, "paused\n", received(t, read))
}

// A read answered not found by a Machine the VM has since left does not end
// the exec, which is read again on the Machine the records then name.
func TestAnExecIsReadOnTheMachineItsVMMovedTo(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	var machines []string
	rt.onExecRead = func(machineID string) error {
		machines = append(machines, machineID)
		if len(machines) > 1 {
			return nil
		}
		rt.setState("pod-1-restored", v1alpha2.MachineState_MACHINE_STATE_RUNNING)
		shim.mu.Lock()
		defer shim.mu.Unlock()
		shim.recs.Containers["pod-1"].MachineID = "pod-1-restored"
		return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine pod-1")
	}
	rt.exitExec(startExec(t, api, shim, ""), "")

	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	assert.Equal(t, []string{"pod-1", "pod-1-restored"}, machines)
}

func kill(t *testing.T, api v1alpha1.ShimServiceClient) {
	t.Helper()
	_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, api, "ctr-1", "")
}

// A reader that drains an ended exec's output slowly, past relayGrace in all,
// gets all of it and the exec's own exit although its container ended.
func TestASlowReaderOfAnEndedContainersExecIsWaitedFor(t *testing.T) {
	const piece = 64 << 10
	rt := newFakeRuntime()
	rt.chunkBytes = piece
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	fifo, r := openReader(t)
	id := startExec(t, api, shim, fifo)
	awaitRelay(t, r)
	output := bytes.Repeat([]byte("x"), 8*piece)
	rt.exitExec(id, string(output))
	kill(t, api)

	var got []byte
	buf := make([]byte, piece)
	for len(got) < len(output) {
		time.Sleep(time.Second)
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		require.NoError(t, err, "the relay ended after %d bytes", len(got))
	}
	assert.Equal(t, output, got)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	waited, err := api.Wait(ctx, &v1alpha1.WaitRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	assert.Equal(t, uint32(3), waited.GetExit().GetStatus())
}

func closeWithin(t *testing.T, shim *Shim) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		shim.Close()
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the node agent's stop waits on a write no reader takes")
	}
}

// blocked waits until the relay's write to r has filled the FIFO.
func blocked(t *testing.T, r *os.File) {
	t.Helper()
	raw, err := r.SyscallConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var held int
		require.NoError(t, raw.Control(func(fd uintptr) { held, err = unix.IoctlGetInt(int(fd), unix.TIOCINQ) }))
		require.NoError(t, err)
		return held >= 64<<10
	}, 5*time.Second, 10*time.Millisecond)
}

// An exec cut short while its reader does not read has its relay end: the
// FIFO's writer is closed.
func TestAnExecCutShortEndsItsBlockedRelay(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	fifo, r := openReader(t)
	id := startExec(t, api, shim, fifo)
	awaitRelay(t, r)
	rt.exitExec(id, strings.Repeat("x", 1<<20))
	blocked(t, r)
	kill(t, api)

	assert.Equal(t, uint32(exitCutShort), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	raw, err := r.SyscallConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var events int16
		require.NoError(t, raw.Control(func(fd uintptr) {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			_, err = unix.Poll(fds, 0)
			events = fds[0].Revents
		}))
		require.NoError(t, err)
		return events&unix.POLLHUP != 0
	}, 2*time.Second, 10*time.Millisecond, "the relay still holds the FIFO")
	_, err = io.Copy(io.Discard, r)
	require.NoError(t, err)
}

// The node agent's stop does not wait on a write its reader does not take, of
// an exec or of a container.
func TestCloseEndsABlockedWrite(t *testing.T) {
	t.Run("exec", func(t *testing.T) {
		rt := newFakeRuntime()
		path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		api := shimClient(t, path)
		startPod(t, api, "pod-1", "ctr-1")
		fifo, r := openReader(t)
		id := startExec(t, api, shim, fifo)
		awaitRelay(t, r)
		rt.exitExec(id, strings.Repeat("x", 1<<20))
		blocked(t, r)
		closeWithin(t, shim)
	})
	t.Run("container", func(t *testing.T) {
		rt := newFakeRuntime()
		path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		api := shimClient(t, path)
		fifo, r := openReader(t)
		startContainerWith(t, api, &v1alpha1.Stdio{Stdout: fifo}, "")
		awaitRelay(t, r)
		rt.mu.Lock()
		e := rt.container("pod-1", "ctr-1").exec
		e.output = bytes.Repeat([]byte("x"), 1<<20)
		e.finish(&v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
		rt.mu.Unlock()
		blocked(t, r)
		closeWithin(t, shim)
	})
}

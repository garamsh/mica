package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// A node agent started again ends an exec whose FIFO nobody reads any more, and
// not as a success: the stop may be what ended the reader's stream.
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

	second, secondShim := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	secondShim.mu.Lock()
	assert.Equal(t, uint64(7), secondShim.recs.Containers["ctr-1"].Execs["e1"].Missing, "an exec that succeeds is answered as failed for these")
	secondShim.mu.Unlock()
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
	rt.set(func() {
		rt.onExec = func(string) {
			_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
			assert.NoError(t, err)
			waitFor(t, api, "ctr-1", "")
		}
	})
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
	rt.set(func() {
		rt.onExecRead = func(string) error {
			time.Sleep(200 * time.Millisecond)
			return nil
		}
	})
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
	rt.set(func() {
		rt.onExecRead = func(string) error {
			if len(failures) == 0 {
				return nil
			}
			err := failures[0]
			failures = failures[1:]
			return err
		}
	})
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
	rt.set(func() {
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
	})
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
	rt.set(func() { rt.chunkBytes = piece })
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

// endExec ends an exec on the runtime with output and exit code 0.
func (f *fakeRuntime) endExec(id string, output []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execs[id].output = output
	f.execs[id].finish(&v1alpha2.ExecRecord{ExecId: id, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
}

// numbered answers size bytes of numbered lines, so a byte lost, repeated or
// moved changes them.
func numbered(size int) []byte {
	var out []byte
	for n := 0; len(out) < size; n++ {
		out = fmt.Appendln(out, n)
	}
	return out[:size]
}

// A command that succeeded, some of whose output the runtime dropped before it
// was relayed, ends as failed, and its reader is told on stderr how much is
// missing. The control is the same command with nothing dropped.
func TestLostOutputFailsTheExec(t *testing.T) {
	for name, tt := range map[string]struct {
		earliest uint64
		terminal bool
		status   uint32
		stdout   string
		stderr   string
	}{
		"nothing lost":       {0, false, 0, "0123456789", ""},
		"lost":               {4, false, exitCutShort, "456789", "mica: 4 bytes of the command's output are missing\n"},
		"lost of a terminal": {4, true, exitCutShort, "456789mica: 4 bytes of the command's output are missing\r\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
			api := shimClient(t, path)
			startPod(t, api, "pod-1", "ctr-1")
			stdout, stderr := filepath.Join(t.TempDir(), "stdout"), filepath.Join(t.TempDir(), "stderr")
			require.NoError(t, os.WriteFile(stdout, nil, 0o600))
			require.NoError(t, os.WriteFile(stderr, nil, 0o600))
			first := true
			rt.set(func() {
				rt.onExecRead = func(string) error {
					if tt.earliest == 0 || !first {
						return nil
					}
					first = false
					return v1alpha2.NewOutputGone("the output before it was dropped", tt.earliest)
				}
			})
			_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess), Stdio: &v1alpha1.Stdio{Stdout: stdout, Stderr: stderr, Terminal: tt.terminal}})
			require.NoError(t, err)
			_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
			require.NoError(t, err)
			shim.mu.Lock()
			id := shim.recs.Containers["ctr-1"].Execs["e1"].RuntimeExecID
			shim.mu.Unlock()
			rt.endExec(id, []byte("0123456789"))

			assert.Equal(t, tt.status, waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
			out, err := os.ReadFile(stdout)
			require.NoError(t, err)
			assert.Equal(t, tt.stdout, string(out))
			told, err := os.ReadFile(stderr)
			require.NoError(t, err)
			assert.Equal(t, tt.stderr, string(told))
		})
	}
}

// A node agent stopped in the middle of an output, its write blocked on a slow
// reader, and started again gives the reader every byte once.
func TestARestartInTheMiddleOfAnOutputNeitherLosesNorRepeats(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	fifo, r := openReader(t)
	id := startExec(t, api, firstShim, fifo)
	awaitRelay(t, r)
	// The containerd shim holds the FIFO open meanwhile.
	held, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer held.Close()
	output := numbered(1 << 20)
	rt.endExec(id, output)
	blocked(t, r)
	got := make([]byte, 96<<10) // whole pages, so the FIFO fills again
	_, err = io.ReadFull(r, got)
	require.NoError(t, err)
	blocked(t, r)
	firstShim.Close()

	second, _ := serveShim(t, statePath, rt, client)
	api = shimClient(t, second)
	rest := make([]byte, len(output)-len(got))
	require.NoError(t, r.SetReadDeadline(time.Now().Add(20*time.Second)))
	_, err = io.ReadFull(r, rest)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(output, append(got, rest...)), "every byte once and in order")
	assert.Zero(t, waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	require.NoError(t, held.Close())
	more, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Empty(t, more, "nothing follows the output")
}

// An exec holds its command for the reader on a runtime whose release has the
// field, and does not send it to an older one.
func TestAnExecHoldsItsOutputWhereTheRuntimeCan(t *testing.T) {
	for release, want := range map[uint32]bool{holdOutputRelease: true, holdOutputRelease - 1: false} {
		rt := newFakeRuntime()
		rt.set(func() { rt.release = release })
		path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		api := shimClient(t, path)
		startPod(t, api, "pod-1", "ctr-1")
		id := startExec(t, api, shim, "")
		rt.mu.Lock()
		assert.Equal(t, want, rt.execs[id].req.GetHoldOutput(), "release %d", release)
		rt.mu.Unlock()
	}
}

// startExecWithInput starts an exec e1 of ctr-1 that runs until it is ended,
// with its stdin at a new FIFO, and answers its id on the runtime and the
// FIFO's write end.
func startExecWithInput(t *testing.T, api v1alpha1.ShimServiceClient, shim *Shim) (string, *os.File) {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess), Stdio: &v1alpha1.Stdio{Stdin: fifo}})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	shim.mu.Lock()
	defer shim.mu.Unlock()
	return shim.recs.Containers["ctr-1"].Execs["e1"].RuntimeExecID, w
}

// Input a command takes in parts, or not at all for a while, as one that waits
// for the reader of its output does, reaches it whole and in order, and so does
// the input's end. A runtime that fails a write meanwhile, or a VM that does not
// run, loses none.
func TestInputTheCommandDoesNotTakeAtOnceReachesItWhole(t *testing.T) {
	rt := newFakeRuntime()
	calls := 0
	rt.set(func() {
		rt.takeInput = func(data []byte) (int, error) {
			calls++
			switch calls % 5 {
			case 1:
				return len(data) / 3, nil
			case 2:
				return 0, nil
			case 3:
				return 0, status.Error(codes.Unavailable, "micad restarts")
			case 4:
				return 0, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "the guest was not reached")
			}
			return len(data), nil
		}
	})
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	id, w := startExecWithInput(t, api, shim)

	input := numbered(200_000)
	_, err := w.Write(input)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	var got []byte
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		got = rt.execs[id].input
		return rt.execs[id].inputClosed
	}, 10*time.Second, 10*time.Millisecond, "the end of the input reaches the command")
	assert.True(t, bytes.Equal(input, got), "%d of %d bytes", len(got), len(input))
}

// Input a running command refuses is read and dropped, so its writer does not
// wait on the shim's end of the FIFO, and micad is not asked again.
func TestInputARunningCommandRefusesIsDropped(t *testing.T) {
	rt := newFakeRuntime()
	var calls atomic.Int32
	rt.set(func() {
		rt.takeInput = func([]byte) (int, error) {
			calls.Add(1)
			return 0, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the exec reads no more input")
		}
	})
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	id, w := startExecWithInput(t, api, shim)

	written := make(chan error, 1)
	go func() {
		_, err := w.Write(make([]byte, 1<<20))
		written <- err
	}()
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the writer waits for a command that takes no more")
	}
	assert.Equal(t, int32(1), calls.Load())
	rt.exitExec(id, "")
	assert.Equal(t, uint32(3), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}

// streamsExec starts an exec e1 of ctr-1 that runs until it is ended, with its
// output in files and its stdin at the path given, and answers its id on the
// runtime and the paths of its stdout and stderr.
func streamsExec(t *testing.T, api v1alpha1.ShimServiceClient, shim *Shim, stdin string) (id, stdout, stderr string) {
	t.Helper()
	stdout, stderr = filepath.Join(t.TempDir(), "stdout"), filepath.Join(t.TempDir(), "stderr")
	require.NoError(t, os.WriteFile(stdout, nil, 0o600))
	require.NoError(t, os.WriteFile(stderr, nil, 0o600))
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess), Stdio: &v1alpha1.Stdio{Stdin: stdin, Stdout: stdout, Stderr: stderr}})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	shim.mu.Lock()
	defer shim.mu.Unlock()
	return shim.recs.Containers["ctr-1"].Execs["e1"].RuntimeExecID, stdout, stderr
}

// A node agent that was killed may have written output it did not record, so an
// exec it relayed goes on to its end and does not end as a success, and its
// reader is told. The control is a node agent that was stopped.
func TestAnExecAKilledNodeAgentRelayedEndsAsFailed(t *testing.T) {
	for name, tt := range map[string]struct {
		killed bool
		status uint32
		stderr string
	}{
		"killed":  {true, exitCutShort, noticeKilled + "\n"},
		"stopped": {false, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			client := rt.serve(t)
			statePath := filepath.Join(t.TempDir(), "state.json")
			first, firstShim := serveShim(t, statePath, rt, client)
			api := shimClient(t, first)
			startPod(t, api, "pod-1", "ctr-1")
			id, stdout, stderr := streamsExec(t, api, firstShim, "")
			firstShim.mu.Lock()
			running, err := os.ReadFile(statePath)
			firstShim.mu.Unlock()
			require.NoError(t, err)
			firstShim.Close()
			if tt.killed {
				// A kill leaves the records as they were while the relay ran.
				require.NoError(t, os.WriteFile(statePath, running, 0o600))
			}

			second, _ := serveShim(t, statePath, rt, client)
			rt.endExec(id, []byte("all of it"))
			api = shimClient(t, second)
			assert.Equal(t, tt.status, waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
			out, err := os.ReadFile(stdout)
			require.NoError(t, err)
			assert.Equal(t, "all of it", string(out))
			told, err := os.ReadFile(stderr)
			require.NoError(t, err)
			assert.Equal(t, tt.stderr, string(told))
		})
	}
}

// Input goes on across a node agent's restart, whole and in order, to its end:
// what the node agent had read and the command not taken is kept, and the shim
// holds the FIFO, so its writer may write and leave meanwhile, or have left with
// its end unread. Where nobody held it, as with an older shim, a writer that left
// may have had more to give, so the command is given the end and the exec fails.
func TestInputGoesOnAcrossARestart(t *testing.T) {
	for name, tt := range map[string]struct {
		held   bool
		leaves bool
		input  string
		status uint32
		stderr string
	}{
		"held":                                  {true, false, "0123456789abc", 0, ""},
		"held, the writer left before the stop": {true, true, "0123456789", 0, ""},
		"not held":                              {false, false, "0123456789", exitCutShort, noticeInputLeft + "\n"},
		"not held, the writer left before that": {false, true, "0123456789", exitCutShort, noticeInputLeft + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			took := false
			rt.set(func() {
				rt.takeInput = func(data []byte) (int, error) {
					if took {
						return 0, nil
					}
					took = true
					return min(4, len(data)), nil
				}
			})
			client := rt.serve(t)
			statePath := filepath.Join(t.TempDir(), "state.json")
			first, firstShim := serveShim(t, statePath, rt, client)
			api := shimClient(t, first)
			startPod(t, api, "pod-1", "ctr-1")
			stdin := filepath.Join(t.TempDir(), "stdin")
			require.NoError(t, syscall.Mkfifo(stdin, 0o600))
			id, _, stderr := streamsExec(t, api, firstShim, stdin)
			w, err := os.OpenFile(stdin, os.O_WRONLY, 0)
			require.NoError(t, err)
			defer w.Close()
			if tt.held {
				// The containerd shim's end.
				defer openStdin(t, stdin).Close()
			}
			_, err = w.WriteString("0123456789")
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				rt.mu.Lock()
				defer rt.mu.Unlock()
				return string(rt.execs[id].input) == "0123"
			}, 5*time.Second, 10*time.Millisecond, "the setup: the command took a part")
			if tt.leaves {
				require.NoError(t, w.Close())
			}
			firstShim.Close()
			if !tt.leaves {
				_, err = w.WriteString("abc")
				if tt.held {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, syscall.EPIPE, "the setup: nobody holds the FIFO")
				}
				require.NoError(t, w.Close())
			}
			rt.mu.Lock()
			rt.takeInput = func(data []byte) (int, error) { return len(data), nil }
			rt.mu.Unlock()

			second, _ := serveShim(t, statePath, rt, client)
			require.Eventually(t, func() bool {
				rt.mu.Lock()
				defer rt.mu.Unlock()
				return rt.execs[id].inputClosed
			}, 5*time.Second, 10*time.Millisecond, "the command is given the end of its input")
			rt.mu.Lock()
			assert.Equal(t, tt.input, string(rt.execs[id].input))
			rt.mu.Unlock()
			rt.endExec(id, nil)

			assert.Equal(t, tt.status, waitFor(t, shimClient(t, second), "ctr-1", "e1").GetExit().GetStatus())
			told, err := os.ReadFile(stderr)
			require.NoError(t, err)
			assert.Equal(t, tt.stderr, string(told))
		})
	}
}

// An input no writer had opened at a stop goes on with one that came while the
// node agent was away. With none, whether one came and left cannot be known, so
// the command is given the end and fails, and waits for no writer for ever.
func TestInputWithNoWriterYetGoesOnAcrossARestart(t *testing.T) {
	for name, tt := range map[string]struct {
		input  string
		status uint32
		stderr string
	}{
		"a writer came": {"late", 0, ""},
		"none came":     {"", exitCutShort, noticeInputLeft + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			client := rt.serve(t)
			statePath := filepath.Join(t.TempDir(), "state.json")
			first, firstShim := serveShim(t, statePath, rt, client)
			api := shimClient(t, first)
			startPod(t, api, "pod-1", "ctr-1")
			stdin := filepath.Join(t.TempDir(), "stdin")
			require.NoError(t, syscall.Mkfifo(stdin, 0o600))
			id, _, stderr := streamsExec(t, api, firstShim, stdin)
			// The containerd shim's end.
			defer openStdin(t, stdin).Close()
			firstShim.Close()
			if tt.input != "" {
				require.NoError(t, os.WriteFile(stdin, []byte(tt.input), 0))
			}

			second, _ := serveShim(t, statePath, rt, client)
			require.Eventually(t, func() bool {
				rt.mu.Lock()
				defer rt.mu.Unlock()
				return rt.execs[id].inputClosed
			}, 5*time.Second, 10*time.Millisecond, "the command is given the end of its input")
			rt.mu.Lock()
			assert.Equal(t, tt.input, string(rt.execs[id].input))
			rt.mu.Unlock()
			rt.endExec(id, nil)
			assert.Equal(t, tt.status, waitFor(t, shimClient(t, second), "ctr-1", "e1").GetExit().GetStatus())
			told, err := os.ReadFile(stderr)
			require.NoError(t, err)
			assert.Equal(t, tt.stderr, string(told))
		})
	}
}

// The end of an input that was read and not taken before a restart, with nobody
// holding the FIFO since, reaches the command, and nothing is said to be missing.
func TestAnInputsEndGoesOnAcrossARestart(t *testing.T) {
	rt := newFakeRuntime()
	var refuse atomic.Bool
	refuse.Store(true)
	var ends atomic.Int32
	rt.set(func() {
		rt.takeInput = func(data []byte) (int, error) {
			if len(data) == 0 && refuse.Load() {
				ends.Add(1)
				return 0, status.Error(codes.Unavailable, "the guest is away")
			}
			return len(data), nil
		}
	})
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	id, w := startExecWithInput(t, api, firstShim)
	_, err := w.WriteString("all of it")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool { return ends.Load() > 0 }, 5*time.Second, 10*time.Millisecond, "the setup: the end is not taken")
	firstShim.Close()
	refuse.Store(false)

	second, _ := serveShim(t, statePath, rt, client)
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.execs[id].inputClosed
	}, 5*time.Second, 10*time.Millisecond, "the command is given the end of its input")
	rt.endExec(id, nil)
	assert.Zero(t, waitFor(t, shimClient(t, second), "ctr-1", "e1").GetExit().GetStatus())
}

// An input whose end reached the command before a restart is over: its FIFO,
// which nobody holds then, is not taken for one whose writer was cut off.
func TestInputThatEndedBeforeARestartIsNotReadAgain(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	first, firstShim := serveShim(t, statePath, rt, client)
	api := shimClient(t, first)
	startPod(t, api, "pod-1", "ctr-1")
	id, w := startExecWithInput(t, api, firstShim)
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool {
		firstShim.mu.Lock()
		defer firstShim.mu.Unlock()
		return firstShim.recs.Containers["ctr-1"].Execs["e1"].InputClosed
	}, 5*time.Second, 10*time.Millisecond, "the setup: the input ended")
	firstShim.Close()

	second, _ := serveShim(t, statePath, rt, client)
	time.Sleep(100 * time.Millisecond)
	rt.endExec(id, nil)
	assert.Zero(t, waitFor(t, shimClient(t, second), "ctr-1", "e1").GetExit().GetStatus())
}

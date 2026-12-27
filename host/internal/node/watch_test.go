package node

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// syncBuffer is a log destination the Shim's goroutines write while a test
// reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// openStdin opens a FIFO's read end as an exec's relay does.
func openStdin(t *testing.T, fifo string) *os.File {
	t.Helper()
	in, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	return in
}

// An exec's stdin FIFO that no writer ever opens does not hold its relay past
// the end of its context, so the node agent's Close does not wait on it.
func TestExecInputWithNoWriterEndsWithItsContext(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	fifo := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		shim.relayInput(ctx, nil, "ctr-1", "e1", "machine-1", "ctr-1", "exec-1", execInput{path: openStdin(t, fifo)})
	}()
	select {
	case <-ended:
		t.Fatal("the relay ended before its context: the FIFO open did not wait for a writer")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay still waits on the FIFO after its context ended")
	}
}

// An input opened with its context already ended answers at once, every
// time: no open is left waiting for a writer that never comes.
func TestExecInputWithAnEndedContextNeverWaits(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), newFakeRuntime(), nil)
	for range 20000 {
		in := openStdin(t, fifo)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			shim.relayInput(ctx, nil, "ctr-1", "e1", "machine-1", "ctr-1", "exec-1", execInput{path: in})
		}()
		select {
		case <-ended:
		case <-time.After(2 * time.Second):
			t.Fatal("the relay still waits for a writer after its context ended")
		}
	}
}

// An input whose writer opens it later is answered once the writer has, and
// reads what the writer wrote to its close: the end of input is the writer's,
// not the empty FIFO's before it.
func TestAwaitWriterWaitsForTheFirstWriter(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	type result struct {
		data []byte
		err  error
	}
	read := make(chan result, 1)
	go func() {
		in, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			err = awaitWriter(in)
		}
		if err != nil {
			read <- result{err: err}
			return
		}
		defer in.Close()
		data, err := io.ReadAll(in)
		read <- result{data, err}
	}()
	select {
	case r := <-read:
		t.Fatalf("the input was answered before any writer opened it: %q, %v", r.data, r.err)
	case <-time.After(50 * time.Millisecond):
	}
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = w.Write([]byte("input"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	select {
	case r := <-read:
		require.NoError(t, r.err)
		assert.Equal(t, "input", string(r.data))
	case <-time.After(2 * time.Second):
		t.Fatal("the input was not answered after its writer wrote and closed it")
	}
}

// A container answered exit 255 because its VM ended with no exit of its own
// is a warning in the node agent's log naming why; a container that exited by
// itself is not.
func TestAContainerEndedWithNoExitOfItsOwnIsLogged(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(rt *fakeRuntime)
		want bool
	}{
		"stopped with no entrypoint end": {func(rt *fakeRuntime) { rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED) }, true},
		"exited by itself": {func(rt *fakeRuntime) {
			rt.endEntrypoint("pod-1", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
			var logged syncBuffer
			shim.log = slog.New(slog.NewTextHandler(&logged, nil))
			api := shimClient(t, path)
			out := filepath.Join(t.TempDir(), "stdout")
			require.NoError(t, os.WriteFile(out, nil, 0o600))
			startContainerWith(t, api, &v1alpha1.Stdio{Stdout: out}, "")

			c.end(rt)
			waitFor(t, api, "ctr-1", "")
			if c.want {
				assert.Contains(t, logged.String(), "container ended with no exit of its own")
				assert.Contains(t, logged.String(), "the Machine stopped")
			} else {
				assert.NotContains(t, logged.String(), "container ended with no exit of its own")
			}
		})
	}
}

// A relay whose output micad no longer holds from where it stopped moves on to
// the earliest offset micad holds, and a failure to record that is logged. The
// control is the same relay with the records writable: no warning, and the
// offset recorded.
func TestAFailedRecordOfTheRelayedOutputIsLogged(t *testing.T) {
	for name, fail := range map[string]bool{"records unwritable": true, "records writable": false} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			rt.set(func() { rt.outputGone = map[string]uint64{"pod-1": 5} })
			dir := t.TempDir()
			var once sync.Once
			rt.set(func() {
				rt.onRead = func(string) {
					if fail {
						once.Do(func() { require.NoError(t, os.RemoveAll(dir)) })
					}
				}
			})
			path, shim := serveShim(t, filepath.Join(dir, "state.json"), rt, rt.serve(t))
			var logged syncBuffer
			shim.log = slog.New(slog.NewTextHandler(&logged, nil))
			api := shimClient(t, path)
			out := filepath.Join(t.TempDir(), "stdout")
			require.NoError(t, os.WriteFile(out, nil, 0o600))
			startContainerWith(t, api, &v1alpha1.Stdio{Stdout: out}, "")

			require.Eventually(t, func() bool {
				shim.mu.Lock()
				defer shim.mu.Unlock()
				return shim.recs.Containers["ctr-1"].Proc.Relayed == 5
			}, 5*time.Second, 10*time.Millisecond, "the setup: the relay moved on to the earliest offset")
			assert.Eventually(t, func() bool {
				return strings.Count(logged.String(), "output was lost before it was relayed") == 1 && strings.Contains(logged.String(), "bytes=5")
			}, 5*time.Second, 10*time.Millisecond, "one warning counts the container's lost output")
			if fail {
				assert.Eventually(t, func() bool { return strings.Contains(logged.String(), "record the relayed output") }, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.NotContains(t, logged.String(), "record the relayed output")
			}
		})
	}
}

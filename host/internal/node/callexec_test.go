package node

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// sleepCall is an exec call whose command runs until it is ended.
const sleepCall = `{"command":["sleep","infinity"]}`

func (f *fakeRuntime) signalsOf(execID string) int {
	n := 0
	for _, call := range f.callsMade() {
		if call == "SignalExec "+execID {
			n++
		}
	}
	return n
}

func callExecsOf(s *Shim) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.recs.CallExecs)
}

// The node agent's stop ends the command of a call in progress, and the call's
// client, which still reads, gets the command's exit.
func TestEndCallsEndsTheCommandOfACallInProgress(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	answered := execInBackground(t, srv)
	id := startedCall(t, rt)
	require.Equal(t, 1, callExecsOf(shim), "the setup: the command is recorded while it runs")

	shim.EndCalls()

	assert.Equal(t, 1, rt.signalsOf(id))
	var e nodeapi.ExecEvent
	select {
	case body := <-answered:
		require.NoError(t, json.Unmarshal(body, &e))
	case <-time.After(5 * time.Second):
		t.Fatal("the call was not answered")
	}
	require.NotNil(t, e.Exit)
	assert.Equal(t, int32(sigKill), e.Exit.Signal)
	assert.Eventually(t, func() bool { return callExecsOf(shim) == 0 }, 5*time.Second, 10*time.Millisecond, "an ended command is forgotten")
}

// A node agent that ended with no stop leaves the commands of its calls, which
// the next one ends as if their callers had left.
func TestTheNextNodeAgentEndsTheCommandsOfCallsAKilledOneLeft(t *testing.T) {
	for _, name := range []string{"exec", "terminal"} {
		t.Run(name, func(t *testing.T) {
			srv, rt, _, killed := newNodeAPIWith(t, cleanPods())
			if name == "terminal" {
				terminalOf(t, srv, rt)
			} else {
				execInBackground(t, srv)
			}
			id := startedCall(t, rt)
			require.Zero(t, rt.signalsOf(id), "the setup: the command runs")
			// What the killed node agent leaves is its state file.
			raw, err := os.ReadFile(killed.path)
			require.NoError(t, err)
			left := filepath.Join(t.TempDir(), "state.json")
			require.NoError(t, os.WriteFile(left, raw, 0o600))

			_, next := serveShim(t, left, rt, rt.serve(t))

			assert.Eventually(t, func() bool { return rt.signalsOf(id) == 1 && callExecsOf(next) == 0 }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// terminalOf opens a terminal, and answers its command's exec id on the runtime
// and the response, whose close is its client's leaving.
func terminalOf(t *testing.T, srv *httptest.Server, rt *fakeRuntime) (string, *http.Response) {
	t.Helper()
	body, input := io.Pipe()
	t.Cleanup(func() { _ = input.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+sandboxPath+"/terminal", body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	go func() {
		_ = json.NewEncoder(input).Encode(nodeapi.TerminalStart{Command: []string{"sh"}, Size: nodeapi.TerminalSize{Rows: 24, Columns: 80}})
	}()
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return startedCall(t, rt), resp
}

// startedCall answers the exec id of the node API command the runtime runs.
func startedCall(t *testing.T, rt *fakeRuntime) string {
	t.Helper()
	var started string
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for id := range rt.execs {
			if strings.HasPrefix(id, "nodeapi-") {
				started = id
			}
		}
		return started != ""
	}, 5*time.Second, 10*time.Millisecond, "no command was started")
	return started
}

// execInBackground makes sleepCall, which is answered nothing before its
// command writes or ends, and passes on the whole answer.
func execInBackground(t *testing.T, srv *httptest.Server) <-chan []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+sandboxPath+"/exec", strings.NewReader(sleepCall))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	answered := make(chan []byte, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		answered <- body
	}()
	return answered
}

// A terminal's command that outlives the hangup its client's leaving sends goes
// on having its output taken, so it does not wait for a reader, until it ends.
func TestTheOutputOfATerminalsCommandThatOutlivesItsHangupIsTaken(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	reads := make(chan struct{}, 16)
	rt.set(func() {
		rt.onExecRead = func(string) error {
			reads <- struct{}{}
			return nil
		}
	})
	rt.set(func() { rt.outlives = true })
	id, resp := terminalOf(t, srv, rt)
	<-reads

	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool { return rt.signalsOf(id) == 1 }, 5*time.Second, 10*time.Millisecond, "the setup: the command was hung up")
	select {
	case <-reads:
	case <-time.After(5 * time.Second):
		t.Fatal("nobody takes the output of the command that runs on")
	}
	require.Equal(t, 1, callExecsOf(shim), "the command is known while it runs")
	rt.mu.Lock()
	rt.execs[id].finish(&v1alpha2.ExecRecord{ExecId: id, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	rt.mu.Unlock()
	assert.Eventually(t, func() bool { return callExecsOf(shim) == 0 }, 5*time.Second, 10*time.Millisecond)
}

// A command micad refused to start is forgotten and not signalled.
func TestACommandThatWasRefusedIsForgotten(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	rt.set(func() { rt.onExec = func(id string) { rt.setState(id, v1alpha2.MachineState_MACHINE_STATE_PAUSED) } })
	resp := call(t, srv, "alice", sandboxPath+"/exec", sleepCall)
	require.NotEqual(t, http.StatusOK, resp.StatusCode)
	assert.Zero(t, callExecsOf(shim))
	assert.NotContains(t, strings.Join(rt.callsMade(), "\n"), "SignalExec")
}

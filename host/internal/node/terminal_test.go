package node

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func TestNodeAPITerminalRelaysBothWays(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	body, input := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+sandboxPath+"/terminal", body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	enc := json.NewEncoder(input)
	go func() {
		_ = enc.Encode(nodeapi.TerminalStart{Command: []string{"sh"}, Env: map[string]string{"TERM": "xterm"}, Size: nodeapi.TerminalSize{Rows: 24, Columns: 80}})
	}()
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "the answer begins before the input ends")
	assert.Equal(t, nodeapi.TerminalContentType, resp.Header.Get("Content-Type"))

	require.NoError(t, enc.Encode(nodeapi.TerminalInput{Data: []byte("ls\n"), Resize: &nodeapi.TerminalSize{Rows: 50, Columns: 132}}))
	require.NoError(t, enc.Encode(nodeapi.TerminalInput{Data: []byte{0x04}}))

	var events []nodeapi.TerminalEvent
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		var e nodeapi.TerminalEvent
		require.NoError(t, json.Unmarshal(lines.Bytes(), &e))
		events = append(events, e)
	}
	_ = input.Close()
	require.Len(t, events, 2)
	assert.Equal(t, "ls\n\x04", string(events[0].Data))
	require.NotNil(t, events[1].Exit)
	assert.Equal(t, int32(0), events[1].Exit.Code)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	assert.Equal(t, []*v1alpha2.TerminalSize{{Rows: 50, Columns: 132}}, rt.resizes)
	var started *v1alpha2.ExecRequest
	for _, e := range rt.execs {
		started = e.req
	}
	require.NotNil(t, started)
	assert.Equal(t, &v1alpha2.TerminalSize{Rows: 24, Columns: 80}, started.GetTerminal())
	assert.Equal(t, "xterm", started.GetEnv()["TERM"])
}

// A terminal some of whose output was lost says so and ends with an exit that is
// no success, and its command is hung up.
func TestNodeAPITerminalWhoseOutputWasLostFails(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	first := true
	rt.onExecRead = func(string) error {
		if !first {
			return nil
		}
		first = false
		return v1alpha2.NewOutputGone("the output before it was dropped", 9)
	}
	body, input := io.Pipe()
	defer input.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+sandboxPath+"/terminal", body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	go func() {
		_ = json.NewEncoder(input).Encode(nodeapi.TerminalStart{Command: []string{"sh"}, Size: nodeapi.TerminalSize{Rows: 24, Columns: 80}})
	}()
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var events []nodeapi.TerminalEvent
	for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
		var e nodeapi.TerminalEvent
		require.NoError(t, json.Unmarshal(lines.Bytes(), &e))
		events = append(events, e)
	}
	require.Len(t, events, 2)
	assert.Equal(t, "mica: 9 bytes of the command's output are missing\r\n", string(events[0].Data))
	require.NotNil(t, events[1].Exit)
	assert.Equal(t, int32(exitCutShort), events[1].Exit.Code)
	assert.Eventually(t, func() bool {
		return strings.Contains(strings.Join(rt.callsMade(), "\n"), "SignalExec nodeapi-terminal-")
	}, 5*time.Second, 10*time.Millisecond)
}

func TestNodeAPITerminalRefusesABadStart(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	for name, body := range map[string]string{
		"empty":         "",
		"no size":       `{"command":["sh"]}`,
		"unknown field": `{"command":["sh"],"size":{"rows":1,"columns":1},"tty":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := call(t, srv, "alice", sandboxPath+"/terminal", body)
			assert.Equal(t, nodeapi.ProblemInvalidRequest.TypeURI(), problemOf(t, resp).Type)
		})
	}
	resp := call(t, srv, "bob", sandboxPath+"/terminal", `{"command":["sh"],"size":{"rows":1,"columns":1}}`)
	assert.Equal(t, nodeapi.ProblemForbidden.TypeURI(), problemOf(t, resp).Type)
}

func TestNodeAPITerminalNeedsHTTP2(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	client := srv.Client()
	client.Transport.(*http.Transport).ForceAttemptHTTP2 = false
	client.Transport.(*http.Transport).TLSClientConfig.NextProtos = []string{"http/1.1"}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+sandboxPath+"/terminal", strings.NewReader(`{"command":["sh"],"size":{"rows":1,"columns":1}}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 1, resp.ProtoMajor)
	p := problemOf(t, resp)
	assert.Equal(t, nodeapi.ProblemInvalidRequest.TypeURI(), p.Type)
	assert.Contains(t, p.Detail, "HTTP/2")
}

// slowInput is a runtime whose command takes no terminal input until
// takeAfter, then all of it, counting the writes.
type slowInput struct {
	v1alpha2.RuntimeServiceClient
	takeAfter time.Time
	writes    atomic.Int32
}

func (s *slowInput) WriteExecInput(_ context.Context, req *v1alpha2.WriteExecInputRequest, _ ...grpc.CallOption) (*v1alpha2.WriteExecInputResponse, error) {
	s.writes.Add(1)
	if time.Now().Before(s.takeAfter) {
		return &v1alpha2.WriteExecInputResponse{AcceptedOffset: req.GetOffset()}, nil
	}
	return &v1alpha2.WriteExecInputResponse{AcceptedOffset: req.GetOffset() + uint64(len(req.GetData()))}, nil
}

// Terminal input a command takes none of is written again after a growing
// wait, not at once: over 200 ms a doubling wait from 5 ms makes about six
// writes, where writing at once makes thousands. The setup checks the
// command took none at first, so the input was written more than once.
func TestTerminalInputTakenByNoneBacksOff(t *testing.T) {
	rt := &slowInput{takeAfter: time.Now().Add(200 * time.Millisecond)}
	end, err := writeTerminalInput(t.Context(), &vm{runtime: rt, machineID: "m"}, "", "e", 0, []byte("hello"), false)
	require.NoError(t, err)
	assert.Equal(t, uint64(5), end)
	require.Greater(t, rt.writes.Load(), int32(1), "the setup: the command took no input at first")
	assert.Less(t, rt.writes.Load(), int32(20), "the writes wait between them")
}

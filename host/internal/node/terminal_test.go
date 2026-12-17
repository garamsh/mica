package node

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

func TestNodeAPITerminalRelaysBothWays(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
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

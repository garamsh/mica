package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
)

const sessions = "/v1/microvms/web/execs/"

// openOutput opens a session's output and returns a reader of its lines.
func openOutput(t *testing.T, e *env, c *http.Client, id string, after string) (*bufio.Scanner, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+e.addr+sessions+id+"/output?after="+after, nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	return bufio.NewScanner(resp.Body), func() { resp.Body.Close(); cancel() }
}

func nextLine(t *testing.T, sc *bufio.Scanner) hostapi.ExecOutputLine {
	t.Helper()
	require.True(t, sc.Scan(), "a line: %v", sc.Err())
	for sc.Text() == "" { // a heartbeat
		require.True(t, sc.Scan(), "a line: %v", sc.Err())
	}
	var line hostapi.ExecOutputLine
	require.NoError(t, json.Unmarshal(sc.Bytes(), &line), sc.Text())
	return line
}

func TestSession_StartsOnceAndIsReadAndFedWhileItRuns(t *testing.T) {
	e, p := running(t)
	start := map[string]any{"command": []string{"echo-stdin"}, "stdin": true}
	code, body := e.do(t, p, "PUT", sessions+"login", start)
	require.Equal(t, 200, code, string(body))
	var s hostapi.ExecSession
	require.NoError(t, json.Unmarshal(body, &s))
	assert.Equal(t, hostapi.ExecSession{ID: "login", State: hostapi.SessionRunning}, s)

	code, _ = e.do(t, p, "PUT", sessions+"login", start)
	assert.Equal(t, 200, code, "the same start again is the same session")
	code, body = e.do(t, p, "PUT", sessions+"login", map[string]any{"command": []string{"other"}, "stdin": true})
	assert.Equal(t, 409, code, "another start under the id: %s", body)

	sc, closeBody := openOutput(t, e, p, "login", "0")
	defer closeBody()
	code, body = e.do(t, p, "POST", sessions+"login/input", hostapi.ExecInputRequest{Offset: 0, Data: []byte("code-1")})
	require.Equal(t, 200, code, string(body))
	assert.JSONEq(t, `{"accepted":6,"closed":false}`, string(body))
	assert.Equal(t, hostapi.ExecOutputLine{Offset: 0, Stream: "stdout", Data: []byte("code-1")}, nextLine(t, sc), "the input reaches the reader that waits")

	code, body = e.do(t, p, "POST", sessions+"login/input", hostapi.ExecInputRequest{Offset: 0, Data: []byte("code-1"), Close: true})
	require.Equal(t, 200, code, string(body))
	assert.JSONEq(t, `{"accepted":6,"closed":true}`, string(body), "a repeat takes nothing twice, and closes")

	last := nextLine(t, sc)
	require.NotNil(t, last.Status, "the last line")
	assert.Equal(t, hostapi.ExecSession{ID: "login", State: hostapi.SessionExited, EndOffset: 6}, *last.Status)
	assert.False(t, sc.Scan(), "nothing after it")
}

func TestSession_AReaderThatCameLateReadsFromItsOffsetAndOneBeforeWhatIsHeldIsRefused(t *testing.T) {
	e, p := running(t)
	code, _ := e.do(t, p, "PUT", sessions+"s1", map[string]any{"command": []string{"echo-stdin"}, "stdin": true})
	require.Equal(t, 200, code)
	_, _ = e.do(t, p, "POST", sessions+"s1/input", hostapi.ExecInputRequest{Data: []byte("abc"), Close: true})

	sc, closeBody := openOutput(t, e, p, "s1", "3")
	defer closeBody()
	assert.Equal(t, uint64(3), nextLine(t, sc).Status.EndOffset, "from the end: only the status")

	e.rt.mu.Lock()
	e.rt.execs["session-s1"].earliest = 5
	e.rt.mu.Unlock()
	code, body := e.do(t, p, "GET", sessions+"s1/output?after=2", nil)
	assert.Equal(t, 410, code, string(body))
	eb := codeOf(t, body)
	assert.Equal(t, hostapi.CodeOutputGone, eb.Code)
	assert.Equal(t, uint64(5), eb.Earliest)
}

func TestSession_RefusesWhatItsBoundsAndStatesDoNotTake(t *testing.T) {
	e, p := running(t)
	code, body := e.do(t, p, "PUT", sessions+"Bad_ID", map[string]any{"command": []string{"x"}})
	assert.Equal(t, 422, code, string(body))
	code, body = e.do(t, p, "PUT", sessions+"ok", map[string]any{"command": []string{"x"}, "timeoutSeconds": hostapi.MaxSessionSeconds + 1})
	assert.Equal(t, 422, code, string(body))
	code, _ = e.do(t, p, "PUT", sessions+"ok", map[string]any{"command": []string{"x"}, "timeoutSeconds": hostapi.MaxSessionSeconds})
	assert.Equal(t, 200, code, "control: the most")

	code, body = e.do(t, p, "POST", sessions+"ok/input", hostapi.ExecInputRequest{Data: []byte("x")})
	assert.Equal(t, 409, code, "a command with no input: %s", body)
	assert.Equal(t, hostapi.CodeExecEnded, codeOf(t, body).Code)
	code, body = e.do(t, p, "POST", sessions+"none/input", hostapi.ExecInputRequest{Data: []byte("x")})
	assert.Equal(t, 404, code, string(body))
	assert.Equal(t, hostapi.CodeExecAbsent, codeOf(t, body).Code)

	_, _ = e.do(t, p, "PUT", sessions+"in", map[string]any{"command": []string{"echo-stdin"}, "stdin": true})
	code, body = e.do(t, p, "POST", sessions+"in/input", hostapi.ExecInputRequest{Offset: 5, Data: []byte("x")})
	assert.Equal(t, 422, code, "an offset past what it took: %s", body)
	code, _ = e.do(t, p, "POST", sessions+"in/input", hostapi.ExecInputRequest{Data: bytes.Repeat([]byte("x"), hostapi.MaxSessionInputWrite+1)})
	assert.Equal(t, 413, code, "a write over the bound")
	code, _ = e.do(t, p, "POST", sessions+"in/input", hostapi.ExecInputRequest{Offset: hostapi.MaxSessionInput, Data: []byte("x")})
	assert.Equal(t, 413, code, "input over the total bound")

	code, _ = e.do(t, p, "POST", "/v1/microvms/web/stop", nil)
	require.Less(t, code, 300)
	code, body = e.do(t, p, "POST", sessions+"in/input", hostapi.ExecInputRequest{Data: []byte("x")})
	assert.Equal(t, 409, code, string(body))
	assert.Equal(t, hostapi.CodeNotRunning, codeOf(t, body).Code, "a microVM that does not run")
}

func TestSession_ASignalEndsItAndTheStatusSaysSo(t *testing.T) {
	e, p := running(t)
	_, _ = e.do(t, p, "PUT", sessions+"sig", map[string]any{"command": []string{"sleep"}})
	code, body := e.do(t, p, "POST", sessions+"sig/signal", hostapi.ExecSignalRequest{Signal: 0})
	assert.Equal(t, 422, code, string(body))
	code, body = e.do(t, p, "POST", sessions+"sig/signal", hostapi.ExecSignalRequest{Signal: 15})
	require.Equal(t, 204, code, string(body))
	code, body = e.do(t, p, "POST", sessions+"sig/signal", hostapi.ExecSignalRequest{Signal: 15})
	assert.Equal(t, 409, code, "a command that has ended: %s", body)

	sc, closeBody := openOutput(t, e, p, "sig", "0")
	defer closeBody()
	_ = nextLine(t, sc)
	st := nextLine(t, sc).Status
	require.NotNil(t, st)
	assert.Equal(t, hostapi.ExecSession{ID: "sig", State: hostapi.SessionExited, Signal: 15, ExitCode: 143, EndOffset: 8}, *st)
}

func TestSession_AGuestAtItsBoundIs429AndACommandThatDidNotStartIsAStatus(t *testing.T) {
	e, p := running(t)
	e.rt.sessionLimit = 1
	code, _ := e.do(t, p, "PUT", sessions+"a", map[string]any{"command": []string{"echo-stdin"}, "stdin": true})
	require.Equal(t, 200, code)
	code, body := e.do(t, p, "PUT", sessions+"b", map[string]any{"command": []string{"echo-stdin"}, "stdin": true})
	assert.Equal(t, 429, code, string(body))
	assert.Equal(t, hostapi.CodeExecLimit, codeOf(t, body).Code)

	// Without an input it is refused too, as every command counts.
	code, body = e.do(t, p, "PUT", sessions+"c", map[string]any{"command": []string{"absent"}})
	assert.Equal(t, 429, code, string(body))

	e.rt.sessionLimit = 0
	code, body = e.do(t, p, "PUT", sessions+"c", map[string]any{"command": []string{"absent"}})
	require.Equal(t, 200, code, string(body))
	var s hostapi.ExecSession
	require.NoError(t, json.Unmarshal(body, &s))
	assert.Equal(t, hostapi.SessionNotStarted, s.State)
	assert.Equal(t, int32(127), s.ExitCode)
}

func TestSession_AReaderMayNotReadOrFeedOne(t *testing.T) {
	e, p := running(t)
	_, _ = e.do(t, p, "PUT", sessions+"r", map[string]any{"command": []string{"echo-stdin"}, "stdin": true})
	reader := e.as(t, ReaderOrganization)
	for _, c := range []struct{ method, path string }{
		{"GET", sessions + "r/output"}, {"PUT", sessions + "r2"}, {"POST", sessions + "r/input"}, {"POST", sessions + "r/signal"},
	} {
		code, _ := e.raw(t, reader, c.method, c.path, []byte("{}"))
		assert.Equal(t, 403, code, c.method+" "+c.path)
	}
}

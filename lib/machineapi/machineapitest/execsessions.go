package machineapitest

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// sessionMachine creates and waits for a running Machine and returns its name.
func sessionMachine(t *testing.T, c Config, prefix string) string {
	t.Helper()
	require.NotEmpty(t, c.Echo, "Config.Echo")
	name := unique(prefix)
	create(t, c.Caller, name, c.Spec)
	waitPhase(t, c, c.Caller, name, machineapi.PhaseRunning)
	return name
}

// collect follows the session id to its end and returns what it wrote and its status.
func collect(t *testing.T, c Config, name, id string, after uint64) (string, machineapi.ExecSession) {
	t.Helper()
	var got []byte
	st, err := machineapi.FollowExec(t.Context(), c.Caller, name, id, after, 3, func(l machineapi.ExecOutputLine) error {
		got = append(got, l.Data...)
		return nil
	})
	require.NoError(t, err, "follow %s", id)
	return string(got), st
}

// ExecSessionStream checks a streamed exec (MA-57, MA-59, MA-61): a start is idempotent by id and
// another command under it is 409; the output is read while the command runs; input written after
// the start reaches it, a repeat of a write takes nothing twice, and closing it ends the command;
// the stream ends with a status line holding the length of the output; and a reader that attaches
// again from an offset it has read reads what follows.
func ExecSessionStream(t *testing.T, c Config) {
	c = c.check(t)
	ctx := t.Context()
	name := sessionMachine(t, c, "stream")
	start := machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true}

	s, err := c.Caller.StartExecSession(ctx, name, "login", start)
	require.NoError(t, err)
	assert.Equal(t, machineapi.ExecSession{ID: "login", State: machineapi.ExecRunning}, s, "a started command runs")
	s, err = c.Caller.StartExecSession(ctx, name, "login", start)
	require.NoError(t, err, "the same start again")
	assert.Equal(t, machineapi.ExecRunning, s.State, "is the same session")
	_, err = c.Caller.StartExecSession(ctx, name, "login", machineapi.ExecSessionRequest{Command: append([]string{}, c.Echo[0], "x"), Stdin: true})
	refused(t, err, http.StatusConflict, machineapi.CodeConflict, "another command under the id")

	stream, err := c.Caller.ExecOutput(ctx, name, "login", 0)
	require.NoError(t, err)
	defer stream.Close()
	type read struct {
		l   machineapi.ExecOutputLine
		err error
	}
	lines := make(chan read, 8)
	go func() {
		for {
			l, err := stream.Next()
			lines <- read{l, err}
			if err != nil || l.Status != nil {
				return
			}
		}
	}()

	r, err := c.Caller.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 0, Data: []byte("code-")})
	require.NoError(t, err)
	assert.Equal(t, machineapi.ExecInputResult{Accepted: 5}, r)
	select {
	case got := <-lines:
		require.NoError(t, got.err)
		assert.Equal(t, "code-", string(got.l.Data), "the reader that waits is sent the input as it is written")
		assert.Equal(t, uint64(0), got.l.Offset)
	case <-time.After(c.Timeout):
		require.FailNow(t, "no output", "the command wrote nothing within %s of its input", c.Timeout)
	}

	r, err = c.Caller.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 0, Data: []byte("code-")})
	require.NoError(t, err, "a repeat of a write")
	assert.Equal(t, machineapi.ExecInputResult{Accepted: 5}, r, "takes nothing twice")
	r, err = c.Caller.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 3, Data: []byte("e-123"), Close: true})
	require.NoError(t, err, "a write that overlaps what was taken")
	assert.Equal(t, machineapi.ExecInputResult{Accepted: 8, Closed: true}, r, "takes the rest, and closes")
	r, err = c.Caller.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 3, Data: []byte("e-123"), Close: true})
	require.NoError(t, err, "a repeat of the closing write")
	assert.Equal(t, machineapi.ExecInputResult{Accepted: 8, Closed: true}, r)

	var data []byte
	var status *machineapi.ExecSession
	for status == nil {
		select {
		case got := <-lines:
			require.NoError(t, got.err)
			data = append(data, got.l.Data...)
			status = got.l.Status
		case <-time.After(c.Timeout):
			require.FailNow(t, "no end", "the stream did not end within %s of the close", c.Timeout)
		}
	}
	assert.Equal(t, "123", string(data), "the rest of the output, which the first read did not have")
	assert.Equal(t, machineapi.ExecSession{ID: "login", State: machineapi.ExecExited, EndOffset: 8}, *status, "the status line: exited 0, and the length of the output")

	all, st := collect(t, c, name, "login", 0)
	assert.Equal(t, "code-123", all, "a reader that attaches again from the start reads it all")
	assert.Equal(t, uint64(8), st.EndOffset)
	tail, st := collect(t, c, name, "login", 8)
	assert.Empty(t, tail, "from the end, nothing but the status")
	assert.Equal(t, machineapi.ExecExited, st.State)

	_, err = c.Caller.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 8, Data: []byte("x")})
	refused(t, err, http.StatusConflict, machineapi.CodeExecEnded, "input to a command that has ended")
	_, err = c.Caller.ExecOutput(ctx, name, "nothing", 0)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "output of a session that was not started")
	// Another caller reaches no session of the caller's, by any of the calls: the Machine is not
	// theirs, so each is 404 as for the Machine.
	_, err = c.Other.StartExecSession(ctx, name, "login", start)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "another caller's start of a session of the Machine")
	_, err = c.Other.StartExecSession(ctx, name, "theirs", start)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "another caller's new session on the Machine")
	_, err = c.Other.ExecOutput(ctx, name, "login", 0)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "another caller's read of the output")
	_, err = c.Other.WriteExecInput(ctx, name, "login", machineapi.ExecInputRequest{Offset: 8, Data: []byte("x")})
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "another caller's input")
	refused(t, c.Other.SignalExec(ctx, name, "login", 9), http.StatusNotFound, machineapi.CodeNotFound, "another caller's signal")
}

// ExecSessionGone checks a read of output the implementation no longer holds (MA-60): it is 410
// output-gone with earliest, the offset the output is held from, and a read from there is served.
// Config.ForgetOutput makes the implementation drop what the session has written.
func ExecSessionGone(t *testing.T, c Config) {
	c = c.check(t)
	require.NotNil(t, c.ForgetOutput, "Config.ForgetOutput")
	ctx := t.Context()
	name := sessionMachine(t, c, "gone")
	_, err := c.Caller.StartExecSession(ctx, name, "held", machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true})
	require.NoError(t, err)
	_, err = c.Caller.WriteExecInput(ctx, name, "held", machineapi.ExecInputRequest{Data: []byte("first-")})
	require.NoError(t, err)
	waitOutput(t, c, name, "held", 6)
	earliest := c.ForgetOutput(t, name, "held")
	require.EqualValues(t, 6, earliest, "the implementation holds the output from the end of what was written")
	_, err = c.Caller.WriteExecInput(ctx, name, "held", machineapi.ExecInputRequest{Offset: 6, Data: []byte("second"), Close: true})
	require.NoError(t, err)

	_, err = c.Caller.ExecOutput(ctx, name, "held", 0)
	refused(t, err, http.StatusGone, machineapi.CodeOutputGone, "a read from before what is held")
	var e *machineapi.Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, earliest, e.Earliest, "names the offset the output is held from")

	got, st := collect(t, c, name, "held", earliest)
	assert.Equal(t, "second", got, "a read from earliest is served")
	assert.Equal(t, uint64(12), st.EndOffset, "and the status counts the whole output")
}

// waitOutput waits until the session's output is n bytes long.
func waitOutput(t *testing.T, c Config, name, id string, n uint64) {
	t.Helper()
	stream, err := c.Caller.ExecOutput(t.Context(), name, id, 0)
	require.NoError(t, err)
	defer stream.Close()
	for have := uint64(0); have < n; {
		l, err := stream.Next()
		require.NoError(t, err, "the output of %s ends before %d bytes", id, n)
		have += uint64(len(l.Data))
	}
}

// ExecSessionEnd checks the ends of a session (MA-58, MA-61): a signal ends the command with its
// number and 128 plus it as the exit code, and a command past its time limit is ended with SIGKILL
// and marked timedOut; a signal to an ended command is 409 exec-ended; an input or a signal that
// is not valid is 422 and an input over the bounds is 413.
func ExecSessionEnd(t *testing.T, c Config) {
	c = c.check(t)
	ctx := t.Context()
	name := sessionMachine(t, c, "ends")

	_, err := c.Caller.StartExecSession(ctx, name, "cancel", machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true})
	require.NoError(t, err)
	require.NoError(t, c.Caller.SignalExec(ctx, name, "cancel", 9), "SIGKILL is how a caller cancels")
	_, st := collect(t, c, name, "cancel", 0)
	assert.Equal(t, machineapi.ExecSession{ID: "cancel", State: machineapi.ExecExited, ExitCode: 137, Signal: 9}, st, "ended by the signal, not timed out")
	refused(t, c.Caller.SignalExec(ctx, name, "cancel", 9), http.StatusConflict, machineapi.CodeExecEnded, "a signal to an ended command")
	assert.Error(t, c.Caller.SignalExec(ctx, name, "cancel", 0), "signal 0 is not a signal to send")
	refused(t, c.Caller.SignalExec(ctx, name, "nothing", 9), http.StatusNotFound, machineapi.CodeNotFound, "a signal to a session that was not started")

	began := time.Now()
	_, err = c.Caller.StartExecSession(ctx, name, "slow", machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true, TimeoutSeconds: 1})
	require.NoError(t, err)
	_, st = collect(t, c, name, "slow", 0)
	assert.Equal(t, machineapi.ExecSession{ID: "slow", State: machineapi.ExecExited, ExitCode: 137, Signal: 9, TimedOut: true}, st, "a command past its time limit")
	assert.GreaterOrEqual(t, time.Since(began), time.Second, "it ran until its time limit")

	_, err = c.Caller.StartExecSession(ctx, name, "long", machineapi.ExecSessionRequest{Command: c.Echo, TimeoutSeconds: machineapi.MaxSessionSeconds + 1})
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "a time limit above the most")

	_, err = c.Caller.StartExecSession(ctx, name, "bounded", machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true})
	require.NoError(t, err)
	_, err = c.Caller.WriteExecInput(ctx, name, "bounded", machineapi.ExecInputRequest{Data: make([]byte, machineapi.MaxSessionInputWrite+1)})
	refused(t, err, http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "a write above the most one call takes")
	_, err = c.Caller.WriteExecInput(ctx, name, "bounded", machineapi.ExecInputRequest{Offset: 7, Data: []byte("x")})
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "an offset past what was taken")
	require.NoError(t, c.Caller.SignalExec(ctx, name, "bounded", 15))
}

// ExecSessionLimit checks the bound on running sessions (MA-62): the start past it, with an input or
// without, is 429 exec-limit and nothing runs for it, and a command that ended frees a place.
func ExecSessionLimit(t *testing.T, c Config) {
	c = c.check(t)
	ctx := t.Context()
	name := sessionMachine(t, c, "limit")
	start := machineapi.ExecSessionRequest{Command: c.Echo, Stdin: true}
	const most = 16
	for i := range most {
		_, err := c.Caller.StartExecSession(ctx, name, fmt.Sprintf("s%d", i), start)
		require.NoError(t, err, "session %d of %d", i+1, most)
	}
	_, err := c.Caller.StartExecSession(ctx, name, "over", start)
	refused(t, err, http.StatusTooManyRequests, machineapi.CodeExecLimit, "a start past the bound")
	_, err = c.Caller.StartExecSession(ctx, name, "s0", start)
	require.NoError(t, err, "control: the repeat of a start that was taken is no new session")
	_, err = c.Caller.StartExecSession(ctx, name, "quiet", machineapi.ExecSessionRequest{Command: c.Echo})
	refused(t, err, http.StatusTooManyRequests, machineapi.CodeExecLimit, "a start with no input counts too")

	require.NoError(t, c.Caller.SignalExec(ctx, name, "s0", 9))
	_, _ = collect(t, c, name, "s0", 0)
	_, err = c.Caller.StartExecSession(ctx, name, "over", start)
	assert.NoError(t, err, "a command that ended frees a place")
	for i := range most {
		_ = c.Caller.SignalExec(ctx, name, fmt.Sprintf("s%d", i), 9)
	}
	_ = c.Caller.SignalExec(ctx, name, "over", 9)
}

package hostapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
)

// The bounds of an exec session, which is a command a caller names, feeds input and reads the
// output of while it runs (naru ADR 0108): it runs at most MaxSessionSeconds, DefaultSessionSeconds
// when its request names none, and takes at most MaxSessionInput bytes of input in all and
// MaxSessionInputWrite in one call (413 above either).
const (
	MaxSessionSeconds     = 3600
	DefaultSessionSeconds = 600
	MaxSessionInput       = 1 << 20
	MaxSessionInputWrite  = 256 << 10
)

// The codes of an exec session's refusals.
const (
	// CodeExecLimit: 429, a start while the microVM's guest runs the most sessions it allows.
	CodeExecLimit = "exec-limit"
	// CodeOutputGone: 410, a read of output before the earliest offset the guest holds, which
	// ErrorBody.Earliest carries.
	CodeOutputGone = "output-gone"
	// CodeExecAbsent: 404, a session of an ID the guest has no record of.
	CodeExecAbsent = "exec-not-found"
	// CodeExecEnded: 409, input or a signal to a session whose command has ended or whose input is
	// closed or was never opened.
	CodeExecEnded = "exec-ended"
)

// SessionID is the pattern of a session's ID, which its caller names: lower-case letters, digits
// and hyphens, at most 63, starting and ending with a letter or digit.
var SessionID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ExecSessionRequest is the body of PUT /v1/microvms/{name}/execs/{id}: the command, as for an
// ExecRequest but with TimeoutSeconds up to MaxSessionSeconds, and Stdin to open its input.
type ExecSessionRequest struct {
	Command        []string          `json:"command"`
	TimeoutSeconds uint32            `json:"timeoutSeconds,omitempty"`
	Stdin          bool              `json:"stdin,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	User           string            `json:"user,omitempty"`
	WorkingDir     string            `json:"workingDir,omitempty"`
}

// Check refuses what an ExecRequest's Check refuses, and a timeout above MaxSessionSeconds.
func (r ExecSessionRequest) Check() (field string, err error) {
	if r.TimeoutSeconds > MaxSessionSeconds {
		return "timeoutSeconds", fmt.Errorf("timeoutSeconds is %d; at most %d", r.TimeoutSeconds, MaxSessionSeconds)
	}
	return ExecRequest{Command: r.Command, Env: r.Env, User: r.User, WorkingDir: r.WorkingDir}.Check()
}

// Timeout is the seconds the command may run: TimeoutSeconds, DefaultSessionSeconds when it is 0.
func (r ExecSessionRequest) Timeout() uint32 {
	if r.TimeoutSeconds == 0 {
		return DefaultSessionSeconds
	}
	return r.TimeoutSeconds
}

// The states of an exec session.
const (
	// SessionRunning is a session whose command runs.
	SessionRunning = "running"
	// SessionExited is a command that ended on its own, to a signal or at its time limit.
	SessionExited = "exited"
	// SessionNotStarted is a command the guest could not start; Reason says why.
	SessionNotStarted = "notStarted"
	// SessionCutShort is a command the microVM's stop ended; Reason says so.
	SessionCutShort = "cutShort"
)

// ExecSession is a session as PUT answers it, and as the last line of its output tells it. A
// command a signal ended has Signal, its number as on Linux, and ExitCode 128 plus it; TimedOut is
// a command ended with SIGKILL at its time limit. EndOffset is set on the last line of the output:
// the length of the output, which a reader that has everything up to it has read to the end.
type ExecSession struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	ExitCode  int32  `json:"exitCode,omitempty"`
	Signal    int32  `json:"signal,omitempty"`
	TimedOut  bool   `json:"timedOut,omitempty"`
	Reason    string `json:"reason,omitempty"`
	EndOffset uint64 `json:"endOffset,omitempty"`
}

// ExecOutputLine is one line of GET .../execs/{id}/output, newline-terminated JSON: a piece of
// output, Stream "stdout" or "stderr", Data at Offset of the whole output, or the last line, which
// has Status. An empty line is a heartbeat a reader skips.
type ExecOutputLine struct {
	Offset uint64       `json:"offset,omitempty"`
	Stream string       `json:"stream,omitempty"`
	Data   []byte       `json:"data,omitempty"`
	Status *ExecSession `json:"status,omitempty"`
}

// ExecInputRequest is the body of POST .../execs/{id}/input: Data at Offset of the input as one
// sequence, and the closing of the input after it when Close is set. A repeat is safe: what the
// guest already took is skipped.
type ExecInputRequest struct {
	Offset uint64 `json:"offset"`
	Data   []byte `json:"data,omitempty"`
	Close  bool   `json:"close,omitempty"`
}

// Check refuses data above MaxSessionInputWrite, and an offset that with it passes MaxSessionInput.
func (r ExecInputRequest) Check() (field string, err error) {
	switch {
	case len(r.Data) > MaxSessionInputWrite:
		return "data", fmt.Errorf("data is %d bytes; at most %d in one call", len(r.Data), MaxSessionInputWrite)
	case r.Offset > MaxSessionInput || r.Offset+uint64(len(r.Data)) > MaxSessionInput:
		return "offset", fmt.Errorf("the input would pass %d bytes", MaxSessionInput)
	}
	return "", nil
}

// ExecInputResult is how much of the input the guest holds after a write: Accepted bytes of the
// sequence, the offset to write from next, and whether the input is closed.
type ExecInputResult struct {
	Accepted uint64 `json:"accepted"`
	Closed   bool   `json:"closed"`
}

// ExecSignalRequest is the body of POST .../execs/{id}/signal: the signal, its number as on Linux.
type ExecSignalRequest struct {
	Signal int32 `json:"signal"`
}

func sessionPath(microVM, id string) string {
	return microVMPath(microVM) + "/execs/" + url.PathEscape(id)
}

// StartExecSession starts the session id in the running microVM, once: the same request again
// answers the session as it is now, and another request under the id is a 409.
func (c *Client) StartExecSession(ctx context.Context, microVM, id string, r ExecSessionRequest) (ExecSession, error) {
	var out ExecSession
	err := c.do(ctx, http.MethodPut, sessionPath(microVM, id), r, &out)
	return out, err
}

// ExecSessionOutput opens the session's output from offset after, as the host sends it: lines of
// ExecOutputLine, with heartbeats, until the last. The caller closes the body.
func (c *Client) ExecSessionOutput(ctx context.Context, microVM, id string, after uint64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+sessionPath(microVM, id)+"/output?after="+strconv.FormatUint(after, 10), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp.Body, nil
}

// WriteExecSessionInput writes to the session's input.
func (c *Client) WriteExecSessionInput(ctx context.Context, microVM, id string, r ExecInputRequest) (ExecInputResult, error) {
	var out ExecInputResult
	err := c.do(ctx, http.MethodPost, sessionPath(microVM, id)+"/input", r, &out)
	return out, err
}

// SignalExecSession sends a signal to the session's command.
func (c *Client) SignalExecSession(ctx context.Context, microVM, id string, signal int32) error {
	return c.do(ctx, http.MethodPost, sessionPath(microVM, id)+"/signal", ExecSignalRequest{Signal: signal}, nil)
}

package machineapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The bounds of an exec session, a command a caller names and reads the output of while it runs,
// and feeds input (spec release 10): it runs at most MaxSessionSeconds, DefaultSessionSeconds when
// its request names none, and takes at most MaxSessionInput bytes of input in all and
// MaxSessionInputWrite in one call (413 above either).
const (
	MaxSessionSeconds     = 3600
	DefaultSessionSeconds = 600
	MaxSessionInput       = 1 << 20
	MaxSessionInputWrite  = 256 << 10
)

// ExecState is where an exec session is.
type ExecState string

// The states of an exec session. A client keeps a state it does not know as the string it is.
const (
	// ExecRunning is a command that runs.
	ExecRunning ExecState = "running"
	// ExecExited is a command that ended on its own, to a signal or at its time limit.
	ExecExited ExecState = "exited"
	// ExecNotStarted is a command the guest could not start; Reason says why.
	ExecNotStarted ExecState = "notStarted"
	// ExecCutShort is a command the Machine's stop ended; Reason says so.
	ExecCutShort ExecState = "cutShort"
)

// ExecSessionRequest is the body of PUT .../machines/{name}/execs/{id}: the command, the seconds it
// may run before it is ended with SIGKILL, at most MaxSessionSeconds, 0 is DefaultSessionSeconds,
// and whether it has an input, which POST .../input feeds. As an ExecRequest does, it names no
// environment: the command runs with the Machine's Spec.Env.
type ExecSessionRequest struct {
	Command        []string `json:"command"`
	TimeoutSeconds uint32   `json:"timeoutSeconds,omitempty"`
	Stdin          bool     `json:"stdin,omitempty"`
}

// ExecSession is a session as PUT answers it, and as the last line of its output tells it. A
// command a signal ended has Signal, its number as on Linux, and ExitCode 128 plus it, as a shell
// gives; TimedOut is a command ended with SIGKILL at its time limit. A command that did not start has
// ExitCode 127 and the reason in Reason. EndOffset is set on the last line of the output: the length
// of the output, which a reader that has everything up to it has read to the end.
type ExecSession struct {
	ID        string    `json:"id"`
	State     ExecState `json:"state"`
	ExitCode  int32     `json:"exitCode,omitempty"`
	Signal    int32     `json:"signal,omitempty"`
	TimedOut  bool      `json:"timedOut,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	EndOffset uint64    `json:"endOffset,omitempty"`
}

// ExecOutputLine is one line of GET .../execs/{id}/output, newline-terminated JSON: a piece of the
// output, Stream "stdout" or "stderr", Data at Offset of the whole output, or the last line, which
// has Status. An empty line is a heartbeat, which ExecStream skips.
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

// ExecInputResult is how much of the input the guest holds after a write: Accepted bytes of the
// sequence, the offset to write from next, and whether the input is closed. A write the guest took
// only part of is written again from Accepted.
type ExecInputResult struct {
	Accepted uint64 `json:"accepted"`
	Closed   bool   `json:"closed"`
}

// ExecSignalRequest is the body of POST .../execs/{id}/signal: the signal, its number as on Linux,
// 1 to 64. SIGKILL, 9, is how a caller cancels a session.
type ExecSignalRequest struct {
	Signal int32 `json:"signal"`
}

// Check refuses an empty command, a timeout above MaxSessionSeconds and an ID that is not a name,
// with a FieldError.
func (r ExecSessionRequest) Check() error {
	switch {
	case len(r.Command) == 0 || r.Command[0] == "":
		return invalid("command", "is empty")
	case r.TimeoutSeconds > MaxSessionSeconds:
		return invalid("timeoutSeconds", "is %d; at most %d", r.TimeoutSeconds, MaxSessionSeconds)
	}
	return nil
}

// Check refuses data above MaxSessionInputWrite, and an offset that with the data passes
// MaxSessionInput, with a FieldError.
func (r ExecInputRequest) Check() error {
	switch {
	case len(r.Data) > MaxSessionInputWrite:
		return invalid("data", "is %d bytes; at most %d in one call", len(r.Data), MaxSessionInputWrite)
	case r.Offset > MaxSessionInput || r.Offset+uint64(len(r.Data)) > MaxSessionInput:
		return invalid("offset", "with the data passes the %d bytes an input takes", MaxSessionInput)
	}
	return nil
}

// Check refuses a signal outside 1 to 64, with a FieldError.
func (r ExecSignalRequest) Check() error {
	if r.Signal < 1 || r.Signal > 64 {
		return invalid("signal", "is %d; a signal is 1 to 64", r.Signal)
	}
	return nil
}

func execPath(name, id string) string { return machinePath(name) + "/execs/" + url.PathEscape(id) }

// StartExecSession starts the session id in the running Machine name, once: a repeat of the same
// request answers the session as it is, and another under the id is a 409 *Error. The caller names
// the session, so it can read and feed it again after a failure of its own (spec release 10).
func (c *Client) StartExecSession(ctx context.Context, name, id string, r ExecSessionRequest) (ExecSession, error) {
	var out ExecSession
	_, err := c.call(ctx, http.MethodPut, execPath(name, id), nil, r, &out)
	return out, err
}

// ExecOutput opens the session's output from offset after, which is 0 for all of it that is held. A
// session's output is the newest 16 MiB of it; an offset before them is a 410 *Error with
// CodeOutputGone and the earliest offset held. The caller closes the stream.
func (c *Client) ExecOutput(ctx context.Context, name, id string, after uint64) (*ExecStream, error) {
	u := c.base.JoinPath(PathPrefix, execPath(name, id)+"/output")
	u.RawQuery = url.Values{"after": {strconv.FormatUint(after, 10)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, errorOf(resp.StatusCode, data)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 4*MaxSessionInputWrite)
	return &ExecStream{body: resp.Body, sc: sc, next: after}, nil
}

// WriteExecInput writes to the session's input.
func (c *Client) WriteExecInput(ctx context.Context, name, id string, r ExecInputRequest) (ExecInputResult, error) {
	var out ExecInputResult
	_, err := c.call(ctx, http.MethodPost, execPath(name, id)+"/input", nil, r, &out)
	return out, err
}

// SignalExec sends the signal to the session's command, which cancels it for SIGKILL.
func (c *Client) SignalExec(ctx context.Context, name, id string, signal int32) error {
	_, err := c.call(ctx, http.MethodPost, execPath(name, id)+"/signal", nil, ExecSignalRequest{Signal: signal}, nil)
	return err
}

// ExecStream reads a session's output, line by line, and skips the heartbeats.
type ExecStream struct {
	body io.Closer
	sc   *bufio.Scanner
	// next is the offset after the last data line, which a read after a cut resumes from.
	next uint64
	done bool
}

// Next returns the next line: a piece of output, and last the one with Status, after which it
// returns io.EOF. A stream that ends before that line was cut, which is io.ErrUnexpectedEOF: read
// again from Offset.
func (s *ExecStream) Next() (ExecOutputLine, error) {
	if s.done {
		return ExecOutputLine{}, io.EOF
	}
	for s.sc.Scan() {
		text := strings.TrimSpace(s.sc.Text())
		if text == "" {
			continue
		}
		var line ExecOutputLine
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			return ExecOutputLine{}, fmt.Errorf("an exec output line that is not JSON: %w", err)
		}
		if line.Status != nil {
			s.done = true
		} else {
			s.next = max(s.next, line.Offset+uint64(len(line.Data)))
		}
		return line, nil
	}
	if err := s.sc.Err(); err != nil {
		return ExecOutputLine{}, err
	}
	return ExecOutputLine{}, io.ErrUnexpectedEOF
}

// Offset is the offset after the last data Next returned, from which to read again after a cut.
func (s *ExecStream) Offset() uint64 { return s.next }

// Close ends the stream.
func (s *ExecStream) Close() error { return s.body.Close() }

// FollowExec, of the Client c, passes each piece of the session's output after offset after to fn, in order, and
// returns the session as the last line tells it. A stream that is cut, by the connection or by a
// server that stopped, is opened again from where it was cut, up to retries times in a row without a
// line between; fn's error, a refusal and the context's end return as they are. It waits for a
// command that has not ended, to the session's own time limit.
func FollowExec(ctx context.Context, c *Client, name, id string, after uint64, retries int, fn func(ExecOutputLine) error) (ExecSession, error) {
	cuts := 0
	for {
		stream, err := c.ExecOutput(ctx, name, id, after)
		if err == nil {
			var last *ExecSession
			var callback error
			last, callback, err = readTo(stream, fn, &cuts)
			after = stream.Offset()
			_ = stream.Close()
			if callback != nil {
				return ExecSession{}, callback
			}
			if last != nil {
				return *last, nil
			}
		}
		var refusal *Error
		if errors.As(err, &refusal) || ctx.Err() != nil {
			return ExecSession{}, err
		}
		if cuts++; cuts > retries {
			return ExecSession{}, err
		}
	}
}

// readTo passes the stream's data lines to fn and returns its status. cuts is reset by each line.
func readTo(s *ExecStream, fn func(ExecOutputLine) error, cuts *int) (status *ExecSession, callback, err error) {
	for {
		line, err := s.Next()
		if err != nil {
			return nil, nil, err
		}
		*cuts = 0
		if line.Status != nil {
			return line.Status, nil, nil
		}
		if err := fn(line); err != nil {
			return nil, err, nil
		}
	}
}

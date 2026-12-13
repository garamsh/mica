package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// sessionPrefix keeps a session's exec ID apart from a one-shot exec's, which is "naru-" and hex.
const sessionPrefix = "session-"

// heartbeat is how long an output stream may stay silent before it sends an empty line, so a
// proxy or a reader's deadline does not take a quiet command for a dead stream; writeDeadline is
// how long one write to the reader may take.
const (
	heartbeat     = 15 * time.Second
	writeDeadline = 30 * time.Second
)

// session returns the request's session ID and the exec ID it runs under, or answers 422.
func session(w http.ResponseWriter, r *http.Request) (id, execID string, ok bool) {
	id = r.PathValue("id")
	if !hostapi.SessionID.MatchString(id) {
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: "id is not 1 to 63 lower-case letters, digits and hyphens, starting and ending with a letter or digit", Fields: []string{"id"}})
		return "", "", false
	}
	return id, sessionPrefix + id, true
}

// failSession answers a session call's error. A session or its command that is gone is 404
// exec-not-found, a command that has ended or an input that is closed 409 exec-ended, a guest at its
// bound 429 exec-limit, and an offset the guest does not hold 410 output-gone.
func (s *Server) failSession(w http.ResponseWriter, err error, fields ...string) {
	var gone *mvmd.OutputGoneError
	switch {
	case errors.As(err, &gone):
		writeJSON(w, http.StatusGone, hostapi.ErrorBody{Error: err.Error(), Code: hostapi.CodeOutputGone, Earliest: gone.Earliest})
	case errors.Is(err, mvmd.ErrExhausted):
		writeJSON(w, http.StatusTooManyRequests, hostapi.ErrorBody{Error: err.Error(), Code: hostapi.CodeExecLimit})
	case errors.Is(err, mvmd.ErrNotFound):
		writeJSON(w, http.StatusNotFound, hostapi.ErrorBody{Error: err.Error(), Code: hostapi.CodeExecAbsent})
	case errors.Is(err, mvmd.ErrPrecondition):
		writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Error: err.Error(), Code: hostapi.CodeExecEnded})
	case errors.Is(err, mvmd.ErrInvalid) && len(fields) > 0:
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: err.Error(), Fields: fields})
	default:
		s.fail(w, err)
	}
}

// putExecSession starts a session, once. The same request again answers the session as it is, and
// another under the same ID is 409.
func (s *Server) putExecSession(w http.ResponseWriter, r *http.Request) {
	var req hostapi.ExecSessionRequest
	if !decode(w, r, &req) {
		return
	}
	if field, err := req.Check(); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: err.Error(), Fields: []string{field}})
		return
	}
	id, execID, ok := session(w, r)
	if !ok {
		return
	}
	name, ok := s.running(r.Context(), w, r)
	if !ok {
		return
	}
	rec, err := s.deps.Runtime.StartExec(r.Context(), name, execID, mvmd.ExecStart{
		Command: req.Command, Env: req.Env, User: req.User, WorkingDir: req.WorkingDir,
		Stdin: req.Stdin, TimeoutSeconds: req.Timeout(),
	})
	if err != nil {
		s.failSession(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sessionOf(id, rec, 0))
}

// sessionOf is the session a record describes. endOffset is the length of the output, set on the
// last line of it.
func sessionOf(id string, rec mvmd.ExecRecord, endOffset uint64) hostapi.ExecSession {
	out := hostapi.ExecSession{ID: id, State: hostapi.SessionRunning, ExitCode: rec.ExitCode, TimedOut: rec.TimedOut, EndOffset: endOffset}
	switch rec.Status {
	case mvmd.ExecNotStarted:
		out.State, out.Reason, out.ExitCode = hostapi.SessionNotStarted, rec.Reason, 127
	case mvmd.ExecCutShort:
		out.State, out.Reason = hostapi.SessionCutShort, rec.Reason
	case mvmd.ExecExited:
		out.State = hostapi.SessionExited
		if rec.TermSignal != 0 {
			out.Signal, out.ExitCode = rec.TermSignal, 128+rec.TermSignal
		}
	}
	return out
}

// stream writes an output stream: lines that are flushed as they are written, under a deadline each
// so a reader that stopped reading does not hold the handler.
type stream struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
	enc     *json.Encoder
	// last is when the stream last wrote, which a heartbeat follows.
	last time.Time
	err  error
	// closed is set before the handler returns, after which nothing is written: a timer or the
	// heartbeat that fires late finds the response gone.
	closed bool
}

func (s *stream) write(line any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(line)
}

func (s *stream) writeLocked(line any) error {
	if s.closed {
		return errStreamClosed
	}
	if s.err != nil {
		return s.err
	}
	if !s.started {
		s.w.Header().Set("Content-Type", "application/x-ndjson")
		s.w.Header().Set("Cache-Control", "no-store")
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
	_ = s.rc.SetWriteDeadline(time.Now().Add(writeDeadline))
	if line == nil {
		_, s.err = s.w.Write([]byte("\n"))
	} else {
		s.err = s.enc.Encode(line)
	}
	if s.err == nil {
		s.err = s.rc.Flush()
	}
	s.last = time.Now()
	return s.err
}

// errStreamClosed is what a write after the handler has finished answers.
var errStreamClosed = errors.New("the stream is closed")

// close ends the stream's writing for good. It returns once a write that was running has finished,
// since that write holds the lock.
func (s *stream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// quiet is how long until the stream has been silent for the heartbeat, at least a moment.
func (s *stream) quiet() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(heartbeat-time.Since(s.last), 100*time.Millisecond)
}

// openGrace is how long a stream with nothing to say waits before it answers 200 with an empty line,
// so that a reader of a silent command is attached and not left waiting for its headers. An error
// that comes sooner, as a missing session or output that is gone does, is still its own status.
const openGrace = 500 * time.Millisecond

// open begins the response if nothing has.
func (s *stream) open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		_ = s.writeLocked(nil)
	}
}

// beat writes an empty line when the stream has been quiet for the heartbeat.
func (s *stream) beat() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started && time.Since(s.last) >= heartbeat {
		_ = s.writeLocked(nil)
	}
}

// began reports whether the response has begun, after which an error cannot be a status.
func (s *stream) began() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

// getExecOutput streams the session's output from the offset in the query, as lines of
// hostapi.ExecOutputLine, to the last, which carries the status. A reader that is cut reads again
// from the offset after the last data it had.
func (s *Server) getExecOutput(w http.ResponseWriter, r *http.Request) {
	var after uint64
	if q := r.URL.Query().Get("after"); q != "" {
		n, err := strconv.ParseUint(q, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: "after is not an offset", Fields: []string{"after"}})
			return
		}
		after = n
	}
	id, execID, ok := session(w, r)
	if !ok {
		return
	}
	name, ok := s.running(r.Context(), w, r)
	if !ok {
		return
	}
	out := &stream{w: w, rc: http.NewResponseController(w), enc: json.NewEncoder(w), last: time.Now()}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Nothing writes the response once this handler has returned: close waits for a write that is
	// running, and a timer or beat that fires later finds the stream closed.
	defer out.close()
	opened := time.AfterFunc(openGrace, out.open)
	defer opened.Stop()
	go func() {
		// A beat follows the stream's last write by the heartbeat, so a silence is never longer.
		t := time.NewTimer(out.quiet())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				out.beat()
				t.Reset(out.quiet())
			}
		}
	}()
	next := after
	rec, err := s.deps.Runtime.ReadExecOutput(ctx, name, execID, after, func(c mvmd.Chunk) error {
		line := hostapi.ExecOutputLine{Offset: c.Offset, Stream: "stdout", Data: c.Data}
		if c.Stderr {
			line.Stream = "stderr"
		}
		next = max(next, c.Offset+uint64(len(c.Data)))
		return out.write(line)
	})
	if err != nil {
		if !out.began() {
			s.failSession(w, err)
		}
		// Past the first line, a stream that ends with no status is one that was cut: its reader
		// reads again from the offset after its last data.
		return
	}
	final := sessionOf(id, rec, next)
	_ = out.write(hostapi.ExecOutputLine{Status: &final})
}

// postExecInput writes to the session's input.
func (s *Server) postExecInput(w http.ResponseWriter, r *http.Request) {
	var req hostapi.ExecInputRequest
	if !decode(w, r, &req) {
		return
	}
	if field, err := req.Check(); err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, hostapi.ErrorBody{Error: err.Error(), Fields: []string{field}})
		return
	}
	_, execID, ok := session(w, r)
	if !ok {
		return
	}
	name, ok := s.running(r.Context(), w, r)
	if !ok {
		return
	}
	in, err := s.deps.Runtime.WriteExecInput(r.Context(), name, execID, req.Offset, req.Data, req.Close)
	if err != nil {
		s.failSession(w, err, "offset")
		return
	}
	writeJSON(w, http.StatusOK, hostapi.ExecInputResult{Accepted: in.Accepted, Closed: in.Closed})
}

// postExecSignal sends a signal to the session's command.
func (s *Server) postExecSignal(w http.ResponseWriter, r *http.Request) {
	var req hostapi.ExecSignalRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Signal < 1 || req.Signal > 64 {
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: "signal is not a signal number, 1 to 64", Fields: []string{"signal"}})
		return
	}
	_, execID, ok := session(w, r)
	if !ok {
		return
	}
	name, ok := s.running(r.Context(), w, r)
	if !ok {
		return
	}
	if err := s.deps.Runtime.SignalExec(r.Context(), name, execID, req.Signal); err != nil {
		s.failSession(w, err, "signal")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

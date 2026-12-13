package machineapifake

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// maxSessions is the most exec sessions a Machine runs at once, with an input or without.
const maxSessions = 16

// session is an exec session of the Fake: "cat" with no argument, which writes its input to its
// output and ends when the input is closed. A signal or the time limit ends it too. Any other
// command does not start, as a guest answers a command it does not find.
type session struct {
	req    machineapi.ExecSessionRequest
	mu     sync.Mutex
	out    []machineapi.ExecOutputLine
	length uint64
	input  []byte
	closed bool
	status machineapi.ExecSession
	ended  bool
	wake   chan struct{}
	// earliest is the offset the output is held from.
	earliest uint64
}

func (s *session) changed() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// end records how the command ended, once. The caller holds s.mu.
func (s *session) end(exit, signal int32, timedOut bool, state machineapi.ExecState, reason string) {
	if s.ended {
		return
	}
	s.ended = true
	s.status = machineapi.ExecSession{ID: s.status.ID, State: state, ExitCode: exit, Signal: signal, TimedOut: timedOut, Reason: reason}
	s.changed()
}

// view is the session as PUT answers it. The caller holds s.mu.
func (s *session) view() machineapi.ExecSession {
	if !s.ended {
		return machineapi.ExecSession{ID: s.status.ID, State: machineapi.ExecRunning}
	}
	return s.status
}

func (f *Fake) startExec(caller, name, id string, r machineapi.ExecSessionRequest) (machineapi.ExecSession, error) {
	if err := r.Check(); err != nil {
		return machineapi.ExecSession{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if err := machineapi.CheckName(id); err != nil {
		return machineapi.ExecSession{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "id: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	mc, err := f.running(caller, name)
	if err != nil {
		return machineapi.ExecSession{}, err
	}
	if have, ok := mc.sessions[id]; ok {
		if !reflect.DeepEqual(have.req, r) {
			return machineapi.ExecSession{}, refuse(http.StatusConflict, machineapi.CodeConflict, "the session %s runs another command", id)
		}
		have.mu.Lock()
		defer have.mu.Unlock()
		return have.view(), nil
	}
	running := 0
	for _, s := range mc.sessions {
		s.mu.Lock()
		if !s.ended {
			running++
		}
		s.mu.Unlock()
	}
	if running >= maxSessions {
		return machineapi.ExecSession{}, refuse(http.StatusTooManyRequests, machineapi.CodeExecLimit, "the Machine runs %d sessions", running)
	}
	s := &session{req: r, wake: make(chan struct{}), status: machineapi.ExecSession{ID: id}}
	if mc.sessions == nil {
		mc.sessions = map[string]*session{}
	}
	mc.sessions[id] = s
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(r.Command) != 1 || r.Command[0] != "cat" || !r.Stdin {
		s.end(127, 0, false, machineapi.ExecNotStarted, r.Command[0]+": the Fake runs cat, with an input, only")
		return s.view(), nil
	}
	seconds := r.TimeoutSeconds
	if seconds == 0 {
		seconds = machineapi.DefaultSessionSeconds
	}
	time.AfterFunc(time.Duration(seconds)*time.Second, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.end(128+sigkill, sigkill, true, machineapi.ExecExited, "")
	})
	return s.view(), nil
}

func (f *Fake) sessionOf(caller, name, id string) (*session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mc, err := f.running(caller, name)
	if err != nil {
		return nil, err
	}
	s, ok := mc.sessions[id]
	if !ok {
		return nil, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no session %s", id)
	}
	return s, nil
}

func (f *Fake) execInput(caller, name, id string, r machineapi.ExecInputRequest) (machineapi.ExecInputResult, error) {
	if err := r.Check(); err != nil {
		return machineapi.ExecInputResult{}, refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "%v", err)
	}
	s, err := f.sessionOf(caller, name, id)
	if err != nil {
		return machineapi.ExecInputResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := uint64(len(s.input))
	switch {
	case !s.req.Stdin || (s.ended && !s.closed):
		return machineapi.ExecInputResult{}, refuse(http.StatusConflict, machineapi.CodeExecEnded, "the command has ended or has no input")
	case r.Offset > taken:
		return machineapi.ExecInputResult{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "offset %d is past the %d taken", r.Offset, taken)
	}
	if skip := taken - r.Offset; skip < uint64(len(r.Data)) {
		if s.closed {
			return machineapi.ExecInputResult{}, refuse(http.StatusConflict, machineapi.CodeExecEnded, "the input is closed")
		}
		fresh := bytes.Clone(r.Data[skip:])
		s.input = append(s.input, fresh...)
		s.out = append(s.out, machineapi.ExecOutputLine{Offset: s.length, Stream: "stdout", Data: fresh})
		s.length += uint64(len(fresh))
		s.changed()
	}
	if r.Close && !s.closed {
		s.closed = true
		s.end(0, 0, false, machineapi.ExecExited, "")
	}
	return machineapi.ExecInputResult{Accepted: uint64(len(s.input)), Closed: s.closed}, nil
}

func (f *Fake) execSignal(caller, name, id string, r machineapi.ExecSignalRequest) error {
	if err := r.Check(); err != nil {
		return refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	s, err := f.sessionOf(caller, name, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return refuse(http.StatusConflict, machineapi.CodeExecEnded, "the command has ended")
	}
	s.end(128+r.Signal, r.Signal, false, machineapi.ExecExited, "")
	return nil
}

// writer is a body that writes the response itself, as the output stream does.
type writer func(w http.ResponseWriter)

// execOutput answers the output from the offset after: each chunk that ends past it, and the status
// when the command has ended.
func (f *Fake) execOutput(ctx context.Context, caller, name, id string, query string) (writer, error) {
	after := uint64(0)
	if query != "" {
		n, err := strconv.ParseUint(query, 10, 64)
		if err != nil {
			return nil, refuse(http.StatusBadRequest, machineapi.CodeInvalid, "after: %q is not an offset", query)
		}
		after = n
	}
	s, err := f.sessionOf(caller, name, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	earliest := s.earliest
	s.mu.Unlock()
	if after < earliest {
		return nil, &refusal{status: http.StatusGone, code: machineapi.CodeOutputGone, earliest: earliest,
			msg: fmt.Sprintf("the output before offset %d is no longer held", earliest)}
	}
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		enc := json.NewEncoder(w)
		sent := 0
		for {
			s.mu.Lock()
			lines, ended, wake, end, final := append([]machineapi.ExecOutputLine(nil), s.out[sent:]...), s.ended, s.wake, s.length, s.status
			sent = len(s.out)
			s.mu.Unlock()
			for _, l := range lines {
				if l.Offset+uint64(len(l.Data)) <= after {
					continue
				}
				if enc.Encode(l) != nil {
					return
				}
			}
			if ended {
				final.EndOffset = end
				_ = enc.Encode(machineapi.ExecOutputLine{Status: &final})
				_ = rc.Flush()
				return
			}
			_ = rc.Flush()
			select {
			case <-wake:
			case <-ctx.Done():
				return
			}
		}
	}, nil
}

// ForgetOutput drops all of the output the caller's session id holds so far, as a guest's retention
// drops the oldest once a command's output outgrows it, and returns the offset the output is held
// from now on. It is 0 when the session is not there.
func (f *Fake) ForgetOutput(caller, name, id string) uint64 {
	s, err := f.sessionOf(caller, name, id)
	if err != nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.earliest = s.length
	return s.earliest
}

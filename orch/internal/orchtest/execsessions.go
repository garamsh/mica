package orchtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

// maxSessions is the most sessions a guest runs, with an input or without, as the real guest's bound is.
const maxSessions = 16

// fakeSession is an exec session of the fake host: "cat" with no argument, which writes its input
// to its output and ends when the input is closed, and "stall", which writes its arguments and runs
// until a signal or its time limit ends it. Any other command does not start.
type fakeSession struct {
	req   hostapi.ExecRequest
	start hostapi.ExecSessionRequest
	mu    sync.Mutex
	// out is the output so far, which a reader waits on, changed closed and replaced at each write.
	out    []hostapi.ExecOutputLine
	length uint64
	input  []byte
	closed bool
	status hostapi.ExecSession
	ended  bool
	// earliest is the offset the output is held from.
	earliest uint64
	changed  chan struct{}
}

func (s *fakeSession) write(data []byte) {
	s.out = append(s.out, hostapi.ExecOutputLine{Offset: s.length, Stream: "stdout", Data: data})
	s.length += uint64(len(data))
	s.wake()
}

func (s *fakeSession) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// end records how the command ended, once.
func (s *fakeSession) end(state string, exit, signal int32, timedOut bool) {
	if s.ended {
		return
	}
	s.ended = true
	s.status = hostapi.ExecSession{ID: s.status.ID, State: state, ExitCode: exit, Signal: signal, TimedOut: timedOut}
	s.wake()
}

func sessionKey(host, microVM, id string) string { return host + "/" + microVM + "/" + id }

func (f *FakeMachineHosts) session(host, microVM, id string) (*fakeSession, error) {
	s, ok := f.sessions[sessionKey(host, microVM, id)]
	if !ok {
		return nil, fmt.Errorf("%w: no session %s", machines.ErrNotFound, id)
	}
	return s, nil
}

func (f *FakeMachineHosts) StartExecSession(_ context.Context, host, microVM, id string, r hostapi.ExecSessionRequest) (hostapi.ExecSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, _, err := f.guest(host, microVM)
	if err != nil {
		return hostapi.ExecSession{}, err
	}
	if _, err := r.Check(); err != nil {
		return hostapi.ExecSession{}, fmt.Errorf("%w: %v", machineapi.ErrInvalid, err)
	}
	h.sessionStarts = append(h.sessionStarts, r)
	key := sessionKey(host, microVM, id)
	if f.sessions == nil {
		f.sessions = map[string]*fakeSession{}
	}
	if have, ok := f.sessions[key]; ok {
		if !reflect.DeepEqual(have.start, r) {
			return hostapi.ExecSession{}, fmt.Errorf("%w: %s runs another command", machines.ErrConflict, id)
		}
		have.mu.Lock()
		defer have.mu.Unlock()
		return sessionState(have), nil
	}
	running := 0
	for k, s := range f.sessions {
		s.mu.Lock()
		if strings.HasPrefix(k, host+"/"+microVM+"/") && !s.ended {
			running++
		}
		s.mu.Unlock()
	}
	if running >= maxSessions {
		return hostapi.ExecSession{}, fmt.Errorf("%w: %d run", machines.ErrExecLimit, running)
	}
	s := &fakeSession{start: r, changed: make(chan struct{}), status: hostapi.ExecSession{ID: id, State: hostapi.SessionRunning}}
	f.sessions[key] = s
	switch r.Command[0] {
	case "cat":
		if len(r.Command) > 1 || !r.Stdin {
			s.end(hostapi.SessionNotStarted, 127, 0, false)
			s.status.Reason = "cat: this fake runs cat with an input and no argument"
		}
	case "stall":
		s.write([]byte(strings.Join(r.Command[1:], " ")))
	default:
		s.end(hostapi.SessionNotStarted, 127, 0, false)
		s.status.Reason = r.Command[0] + ": not found"
	}
	if !s.ended {
		time.AfterFunc(time.Duration(r.Timeout())*time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.end(hostapi.SessionExited, 137, 9, true)
		})
	}
	return sessionState(s), nil
}

// snapshot is the session as it is now. The caller holds its lock, or has it to itself.
func sessionState(s *fakeSession) hostapi.ExecSession {
	out := s.status
	if !s.ended {
		out = hostapi.ExecSession{ID: s.status.ID, State: hostapi.SessionRunning}
	}
	return out
}

func (f *FakeMachineHosts) ExecSessionOutput(ctx context.Context, host, microVM, id string, after uint64) (io.ReadCloser, error) {
	f.mu.Lock()
	_, _, err := f.guest(host, microVM)
	var s *fakeSession
	if err == nil {
		s, err = f.session(host, microVM, id)
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	earliest := s.earliest
	s.mu.Unlock()
	if after < earliest {
		return nil, &machines.OutputGoneError{Earliest: earliest, Message: fmt.Sprintf("the output before offset %d is no longer held", earliest)}
	}
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		enc := json.NewEncoder(pw)
		sent := 0
		for {
			s.mu.Lock()
			lines, ended, wake := append([]hostapi.ExecOutputLine(nil), s.out[sent:]...), s.ended, s.changed
			sent = len(s.out)
			final := s.status
			end := s.length
			s.mu.Unlock()
			for _, l := range lines {
				if l.Offset+uint64(len(l.Data)) <= after {
					continue
				}
				if err := enc.Encode(l); err != nil {
					return
				}
			}
			if ended {
				final.EndOffset = end
				_ = enc.Encode(hostapi.ExecOutputLine{Status: &final})
				_ = pw.Close()
				return
			}
			select {
			case <-wake:
			case <-ctx.Done():
				_ = pw.CloseWithError(ctx.Err())
				return
			}
		}
	}()
	return struct {
		io.Reader
		io.Closer
	}{pr, closer(func() error { cancel(); return pr.Close() })}, nil
}

type closer func() error

func (c closer) Close() error { return c() }

func (f *FakeMachineHosts) WriteExecInput(_ context.Context, host, microVM, id string, r hostapi.ExecInputRequest) (hostapi.ExecInputResult, error) {
	f.mu.Lock()
	_, _, err := f.guest(host, microVM)
	var s *fakeSession
	if err == nil {
		s, err = f.session(host, microVM, id)
	}
	f.mu.Unlock()
	if err != nil {
		return hostapi.ExecInputResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := uint64(len(s.input))
	switch {
	case !s.start.Stdin || (s.ended && !s.closed):
		return hostapi.ExecInputResult{}, fmt.Errorf("%w: the command has ended or has no input", machines.ErrExecEnded)
	case r.Offset > taken:
		return hostapi.ExecInputResult{}, fmt.Errorf("%w: offset %d is past the %d taken", machineapi.ErrInvalid, r.Offset, taken)
	}
	if skip := taken - r.Offset; skip < uint64(len(r.Data)) {
		if s.closed {
			return hostapi.ExecInputResult{}, fmt.Errorf("%w: the input is closed", machines.ErrExecEnded)
		}
		fresh := bytes.Clone(r.Data[skip:])
		s.input = append(s.input, fresh...)
		s.write(fresh)
	}
	if r.Close && !s.closed {
		s.closed = true
		s.end(hostapi.SessionExited, 0, 0, false)
	}
	return hostapi.ExecInputResult{Accepted: uint64(len(s.input)), Closed: s.closed}, nil
}

func (f *FakeMachineHosts) SignalExecSession(_ context.Context, host, microVM, id string, signal int32) error {
	f.mu.Lock()
	_, _, err := f.guest(host, microVM)
	var s *fakeSession
	if err == nil {
		s, err = f.session(host, microVM, id)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return fmt.Errorf("%w: the command has ended", machines.ErrExecEnded)
	}
	s.end(hostapi.SessionExited, 128+signal, signal, false)
	return nil
}

// SessionStarts are the sessions asked of the host, as it was sent them.
func (f *FakeMachineHosts) SessionStarts(id string) []hostapi.ExecSessionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostapi.ExecSessionRequest(nil), f.hosts[id].sessionStarts...)
}

// ForgetOutput drops all of the output the session holds so far, as a guest's retention drops the
// oldest, and returns the offset the output is held from now on; 0 when there is no such session.
func (f *FakeMachineHosts) ForgetOutput(host, microVM, id string) uint64 {
	f.mu.Lock()
	s, err := f.session(host, microVM, id)
	f.mu.Unlock()
	if err != nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.earliest = s.length
	return s.earliest
}

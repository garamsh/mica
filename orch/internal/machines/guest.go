package machines

import (
	"context"
	"fmt"
	"io"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// guest returns the host and microVM of the caller's Machine when it runs. The member that took
// the call reaches the host itself: a guest call is no state, and does not pass through the leader.
// It also returns the Machine's spec, which an exec takes its environment from.
func (s *service) guest(ctx context.Context, caller, name string) (host, microVM string, spec machineapi.Spec, err error) {
	r, _, err := s.store.Machine(ctx, caller, name)
	if err != nil {
		return "", "", machineapi.Spec{}, notFound(err, "Machine", name)
	}
	if r.Status.Phase != machineapi.PhaseRunning || r.Binding == nil {
		return "", "", machineapi.Spec{}, fmt.Errorf("%w: %s is %s", ErrNotRunning, name, r.Status.Phase)
	}
	if s.guests == nil {
		return "", "", machineapi.Spec{}, fmt.Errorf("%w: this member reaches no host", ErrHostUnavailable)
	}
	return r.Binding.Host, r.Binding.MicroVM(r.ID), r.Spec, nil
}

func (s *service) Exec(ctx context.Context, caller, name string, req machineapi.ExecRequest) (machineapi.ExecResult, error) {
	if err := req.Check(); err != nil {
		return machineapi.ExecResult{}, err
	}
	host, vm, spec, err := s.guest(ctx, caller, name)
	if err != nil {
		return machineapi.ExecResult{}, err
	}
	// An exec runs as the entrypoint does: the Machine's env, user and working directory are sent
	// with each exec, and an exec takes none of its own.
	out, err := s.guests.Exec(ctx, host, vm, hostapi.ExecRequest{Command: req.Command, TimeoutSeconds: req.TimeoutSeconds, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir})
	if err != nil {
		return machineapi.ExecResult{}, err
	}
	return machineapi.ExecResult{ExitCode: out.ExitCode, Signal: out.Signal, TimedOut: out.TimedOut, Stdout: out.Stdout, Stderr: out.Stderr}, nil
}

func (s *service) ReadFile(ctx context.Context, caller, name, path string) ([]byte, error) {
	if err := machineapi.CheckPath(path); err != nil {
		return nil, err
	}
	host, vm, _, err := s.guest(ctx, caller, name)
	if err != nil {
		return nil, err
	}
	return s.guests.ReadFile(ctx, host, vm, path)
}

func (s *service) WriteFile(ctx context.Context, caller, name, path string, content []byte) error {
	if err := machineapi.CheckPath(path); err != nil {
		return err
	}
	if len(content) > machineapi.MaxGuestBytes {
		return ErrTooLarge
	}
	host, vm, _, err := s.guest(ctx, caller, name)
	if err != nil {
		return err
	}
	return s.guests.WriteFile(ctx, host, vm, path, content)
}

// checkExecID refuses an ID that is not a name, as a Machine's is.
func checkExecID(id string) error {
	if err := machineapi.CheckName(id); err != nil {
		return fmt.Errorf("%w: the exec session id: %v", machineapi.ErrInvalid, err)
	}
	return nil
}

func (s *service) StartExecSession(ctx context.Context, caller, name, id string, req machineapi.ExecSessionRequest) (machineapi.ExecSession, error) {
	if err := checkExecID(id); err != nil {
		return machineapi.ExecSession{}, err
	}
	if err := req.Check(); err != nil {
		return machineapi.ExecSession{}, err
	}
	host, vm, spec, err := s.guest(ctx, caller, name)
	if err != nil {
		return machineapi.ExecSession{}, err
	}
	out, err := s.guests.StartExecSession(ctx, host, vm, id, hostapi.ExecSessionRequest{Command: req.Command, TimeoutSeconds: req.TimeoutSeconds, Stdin: req.Stdin, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir})
	return sessionOf(out), err
}

func sessionOf(s hostapi.ExecSession) machineapi.ExecSession {
	return machineapi.ExecSession{ID: s.ID, State: machineapi.ExecState(s.State), ExitCode: s.ExitCode, Signal: s.Signal, TimedOut: s.TimedOut, Reason: s.Reason, EndOffset: s.EndOffset}
}

func (s *service) ExecOutput(ctx context.Context, caller, name, id string, after uint64) (io.ReadCloser, error) {
	if err := checkExecID(id); err != nil {
		return nil, err
	}
	host, vm, _, err := s.guest(ctx, caller, name)
	if err != nil {
		return nil, err
	}
	return s.guests.ExecSessionOutput(ctx, host, vm, id, after)
}

func (s *service) WriteExecInput(ctx context.Context, caller, name, id string, req machineapi.ExecInputRequest) (machineapi.ExecInputResult, error) {
	if err := checkExecID(id); err != nil {
		return machineapi.ExecInputResult{}, err
	}
	if err := req.Check(); err != nil {
		return machineapi.ExecInputResult{}, fmt.Errorf("%w: %v", ErrTooLarge, err)
	}
	host, vm, _, err := s.guest(ctx, caller, name)
	if err != nil {
		return machineapi.ExecInputResult{}, err
	}
	out, err := s.guests.WriteExecInput(ctx, host, vm, id, hostapi.ExecInputRequest{Offset: req.Offset, Data: req.Data, Close: req.Close})
	return machineapi.ExecInputResult{Accepted: out.Accepted, Closed: out.Closed}, err
}

func (s *service) SignalExec(ctx context.Context, caller, name, id string, signal int32) error {
	if err := checkExecID(id); err != nil {
		return err
	}
	if err := (machineapi.ExecSignalRequest{Signal: signal}).Check(); err != nil {
		return err
	}
	host, vm, _, err := s.guest(ctx, caller, name)
	if err != nil {
		return err
	}
	return s.guests.SignalExecSession(ctx, host, vm, id, signal)
}

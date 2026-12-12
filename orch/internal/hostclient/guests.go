package hostclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

// execMargin is how much longer than its timeout an exec's call to the host may take: the host
// ends the command at the timeout and then reads its record.
const execMargin = time.Minute

// guest returns the API of the admitted host, read from the inventory: a guest call is made by the
// member that took it, which has no pass of its own.
func (m *MachineHosts) guest(ctx context.Context, hostID string) (*hostapi.Client, error) {
	admitted, err := reached(ctx, m.c.inv)
	if err != nil {
		return nil, fmt.Errorf("%w: read the inventory: %v", machines.ErrHostUnavailable, err)
	}
	for _, h := range admitted {
		if h.ID == hostID {
			return m.c.api(h), nil
		}
	}
	return nil, fmt.Errorf("%w: host %s is not admitted", machines.ErrHostUnavailable, hostID)
}

func (m *MachineHosts) Exec(ctx context.Context, host, microVM string, r hostapi.ExecRequest) (hostapi.ExecResult, error) {
	api, err := m.guest(ctx, host)
	if err != nil {
		return hostapi.ExecResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.Timeout())*time.Second+execMargin)
	defer cancel()
	out, err := api.Exec(ctx, microVM, r)
	return out, guestError(err)
}

func (m *MachineHosts) ReadFile(ctx context.Context, host, microVM, path string) ([]byte, error) {
	api, err := m.guest(ctx, host)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	b, err := api.ReadFile(ctx, microVM, path)
	return b, guestError(err)
}

func (m *MachineHosts) WriteFile(ctx context.Context, host, microVM, path string, content []byte) error {
	api, err := m.guest(ctx, host)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return guestError(api.WriteFile(ctx, microVM, path, content))
}

// guestError is the host's answer to a guest call as the Machine domain names it. A microVM the
// host has not is one that does not run there; what is not a refusal of the request is the host
// not answering.
func guestError(err error) error {
	if err == nil {
		return nil
	}
	var he *hostapi.Error
	if !errors.As(err, &he) {
		return fmt.Errorf("%w: %v", machines.ErrHostUnavailable, err)
	}
	switch {
	case he.Status == http.StatusNotFound && he.Code == hostapi.CodeFileNotFound:
		return fmt.Errorf("%w: %s", machines.ErrFileNotFound, he.Message)
	case he.Status == http.StatusConflict && he.Code == hostapi.CodeNotRunning, he.Status == http.StatusNotFound:
		return fmt.Errorf("%w: %s", machines.ErrNotRunning, he.Message)
	case he.Status == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: %s", machines.ErrTooLarge, he.Message)
	case he.Status == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s", machineapi.ErrInvalid, he.Message)
	}
	return fmt.Errorf("%w: %v", machines.ErrHostUnavailable, err)
}

func (m *MachineHosts) StartExecSession(ctx context.Context, host, microVM, id string, r hostapi.ExecSessionRequest) (hostapi.ExecSession, error) {
	api, err := m.guest(ctx, host)
	if err != nil {
		return hostapi.ExecSession{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := api.StartExecSession(ctx, microVM, id, r)
	return out, sessionError(err)
}

// ExecSessionOutput opens the host's stream, which the caller reads for as long as the session runs:
// it takes no timeout of its own, and the caller's context ends it.
func (m *MachineHosts) ExecSessionOutput(ctx context.Context, host, microVM, id string, after uint64) (io.ReadCloser, error) {
	api, err := m.guest(ctx, host)
	if err != nil {
		return nil, err
	}
	body, err := api.ExecSessionOutput(ctx, microVM, id, after)
	return body, sessionError(err)
}

func (m *MachineHosts) WriteExecInput(ctx context.Context, host, microVM, id string, r hostapi.ExecInputRequest) (hostapi.ExecInputResult, error) {
	api, err := m.guest(ctx, host)
	if err != nil {
		return hostapi.ExecInputResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := api.WriteExecSessionInput(ctx, microVM, id, r)
	return out, sessionError(err)
}

func (m *MachineHosts) SignalExecSession(ctx context.Context, host, microVM, id string, signal int32) error {
	api, err := m.guest(ctx, host)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return sessionError(api.SignalExecSession(ctx, microVM, id, signal))
}

// sessionError is guestError with the refusals of an exec session: a session the guest has not is
// not found, another command under its id a conflict, a guest at its bound the limit, a command that
// ended its end, and an offset it no longer holds the earliest it does.
func sessionError(err error) error {
	var he *hostapi.Error
	if !errors.As(err, &he) {
		return guestError(err)
	}
	switch {
	case he.Code == hostapi.CodeExecAbsent:
		return fmt.Errorf("%w: %s", machines.ErrNotFound, he.Message)
	case he.Code == hostapi.CodeExecLimit:
		return fmt.Errorf("%w: %s", machines.ErrExecLimit, he.Message)
	case he.Code == hostapi.CodeExecEnded:
		return fmt.Errorf("%w: %s", machines.ErrExecEnded, he.Message)
	case he.Code == hostapi.CodeOutputGone:
		return &machines.OutputGoneError{Earliest: he.Earliest, Message: he.Message}
	case he.Status == http.StatusConflict && he.Code == "":
		return fmt.Errorf("%w: %s", machines.ErrConflict, he.Message)
	}
	return guestError(err)
}

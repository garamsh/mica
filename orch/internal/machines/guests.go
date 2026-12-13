package machines

import (
	"context"
	"io"

	"github.com/garamsh/mvmd/lib/hostapi"
)

// Guests reaches a microVM's guest on its host. A call answers ErrNotRunning for a microVM that
// does not run or is not on the host, ErrFileNotFound for a file the guest has not, ErrTooLarge
// above hostapi.MaxGuestBytes, machineapi.ErrInvalid for a request the host refuses, and
// ErrHostUnavailable when the host does not answer.
type Guests interface {
	Exec(ctx context.Context, host, microVM string, r hostapi.ExecRequest) (hostapi.ExecResult, error)
	ReadFile(ctx context.Context, host, microVM, path string) ([]byte, error)
	WriteFile(ctx context.Context, host, microVM, path string, content []byte) error
	// The calls of an exec session (naru ADR 0148). A session the guest has no record of is
	// ErrNotFound, another command under the id ErrConflict, a guest at its bound ErrExecLimit, input
	// or a signal to a command that has ended ErrExecEnded, and an offset the guest no longer holds
	// an *OutputGoneError.
	StartExecSession(ctx context.Context, host, microVM, id string, r hostapi.ExecSessionRequest) (hostapi.ExecSession, error)
	// ExecSessionOutput opens the session's output as the host sends it, lines of
	// hostapi.ExecOutputLine; the caller closes it.
	ExecSessionOutput(ctx context.Context, host, microVM, id string, after uint64) (io.ReadCloser, error)
	WriteExecInput(ctx context.Context, host, microVM, id string, r hostapi.ExecInputRequest) (hostapi.ExecInputResult, error)
	SignalExecSession(ctx context.Context, host, microVM, id string, signal int32) error
}

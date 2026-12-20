// Package forward is the core of containerd-shim-mvmd-v2: it turns containerd's
// Task API calls into shim API requests to the node agent on the same node and
// does no VM work of its own (ADR 0126).
package forward

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// The failures a caller branches on, each the node agent's answer but
// ErrUnavailable, which is also a node agent that could not be reached, as
// while it restarts.
var (
	ErrNotFound           = errors.New("not found")
	ErrAlreadyExists      = errors.New("already exists")
	ErrFailedPrecondition = errors.New("failed precondition")
	ErrInvalid            = errors.New("invalid")
	ErrUnavailable        = errors.New("unavailable")
)

// Stdio names the host paths containerd opened for a process's streams.
type Stdio struct {
	Stdin, Stdout, Stderr string
	Terminal              bool
}

// Mount is a root filesystem mount containerd passes a container.
type Mount struct {
	Type, Source, Target string
	Options              []string
}

// CreateTask is a Task API create: a container's id, its bundle directory and
// what containerd prepared for it.
type CreateTask struct {
	ID     string
	Bundle string
	Rootfs []Mount
	Stdio  Stdio
}

// ExecProcess is a Task API exec: a process to register in a container, its
// OCI process object as JSON.
type ExecProcess struct {
	ContainerID, ExecID string
	Spec                []byte
	Stdio               Stdio
}

// Status is a process's status.
type Status int

// The statuses a process takes.
const (
	StatusUnknown Status = iota
	StatusCreated
	StatusRunning
	StatusStopped
	StatusPaused
)

// Exit is how a process ended.
type Exit struct {
	Status uint32
	At     time.Time
}

// State is a process's state as the node agent answers it.
type State struct {
	Status Status
	Pid    uint32
	// Exit is set once Status is StatusStopped.
	Exit   *Exit
	Stdio  Stdio
	Bundle string
}

// Forwarder sends each call to the node agent for the runtime handler it was
// connected for.
type Forwarder struct {
	conn    *grpc.ClientConn
	api     v1alpha1.ShimServiceClient
	handler string
}

// Connect dials the node agent's socket that cfg names and checks that it
// serves the shim API version this shim speaks. opts are added to the
// connection's own, such as the stats handler that traces each call.
func Connect(ctx context.Context, cfg Config, opts ...grpc.DialOption) (*Forwarder, error) {
	conn, err := shimapi.Dial(ctx, cfg.Socket, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to the node agent: %w", err)
	}
	return &Forwarder{conn: conn, api: v1alpha1.NewShimServiceClient(conn), handler: cfg.RuntimeHandler}, nil
}

// Close closes the connection to the node agent.
func (f *Forwarder) Close() error {
	return f.conn.Close()
}

// translate turns the node agent's status into the sentinel a caller branches
// on, keeping its message.
func translate(call string, err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("%s: %v", call, err)
	}
	var sentinel error
	switch st.Code() {
	case codes.NotFound:
		sentinel = ErrNotFound
	case codes.AlreadyExists:
		sentinel = ErrAlreadyExists
	case codes.FailedPrecondition:
		sentinel = ErrFailedPrecondition
	case codes.InvalidArgument:
		sentinel = ErrInvalid
	case codes.Unavailable:
		sentinel = ErrUnavailable
	default:
		return fmt.Errorf("%s: node agent answered %v: %s", call, st.Code(), st.Message())
	}
	return fmt.Errorf("%s: %w: %s", call, sentinel, st.Message())
}

func toStdio(s Stdio) *v1alpha1.Stdio {
	return &v1alpha1.Stdio{Stdin: s.Stdin, Stdout: s.Stdout, Stderr: s.Stderr, Terminal: s.Terminal}
}

func fromStdio(s *v1alpha1.Stdio) Stdio {
	return Stdio{Stdin: s.GetStdin(), Stdout: s.GetStdout(), Stderr: s.GetStderr(), Terminal: s.GetTerminal()}
}

func fromExit(e *v1alpha1.Exit) *Exit {
	if e == nil {
		return nil
	}
	return &Exit{Status: e.GetStatus(), At: e.GetExitedAt().AsTime()}
}

func fromStatus(s v1alpha1.Status) Status {
	switch s {
	case v1alpha1.Status_STATUS_CREATED:
		return StatusCreated
	case v1alpha1.Status_STATUS_RUNNING:
		return StatusRunning
	case v1alpha1.Status_STATUS_STOPPED:
		return StatusStopped
	case v1alpha1.Status_STATUS_PAUSED:
		return StatusPaused
	default:
		return StatusUnknown
	}
}

// Package shimapifake is an in-memory implementation of the shim API, the
// reference the conformance suite runs against and the node agent a shim's
// tests talk to. Its processes run until a signal ends them, and every
// signal does, with the exit status 128 plus the signal.
package shimapifake

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/shimapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// Fake serves the shim API from memory.
type Fake struct {
	v1alpha1.UnimplementedShimServiceServer

	mu       sync.Mutex
	versions []string
	// Release is the release Info answers, "" for an unstamped node agent.
	Release    string
	nextPID    uint32
	containers map[string]*container
}

type container struct {
	create *v1alpha1.CreateRequest
	proc   *process
	execs  map[string]*process
}

type process struct {
	exec   *v1alpha1.ExecRequest
	status v1alpha1.Status
	pid    uint32
	stdio  *v1alpha1.Stdio
	exit   *v1alpha1.Exit
	done   chan struct{}
}

// New returns a Fake that serves shimapi.Version.
func New() *Fake {
	return NewServing(shimapi.Version)
}

// NewServing returns a Fake whose Info answers versions, for a client's test
// of a node agent that serves another version.
func NewServing(versions ...string) *Fake {
	return &Fake{versions: versions, nextPID: 1000, containers: map[string]*container{}}
}

// Serve serves f on a Unix socket in a directory of its own until the test
// ends, and returns the socket's path.
func Serve(t testing.TB, f *Fake) string {
	t.Helper()
	// A Unix socket path is at most 107 bytes, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "shimapi")
	if err != nil {
		t.Fatalf("make socket directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "shim.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return path
}

// Created answers a copy of the create request that made the container, while
// the fake holds it.
func (f *Fake) Created(containerID string) (*v1alpha1.CreateRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[containerID]
	if !ok {
		return nil, false
	}
	return proto.CloneOf(c.create), true
}

// Registered answers a copy of the exec request that registered the process,
// while the fake holds it.
func (f *Fake) Registered(containerID, execID string) (*v1alpha1.ExecRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[containerID]
	if !ok {
		return nil, false
	}
	p, ok := c.execs[execID]
	if !ok {
		return nil, false
	}
	return proto.CloneOf(p.exec), true
}

type validator interface{ Validate() error }

func validate(req validator) error {
	if err := req.Validate(); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

func notFound(containerID, execID string) error {
	if execID == "" {
		return status.Errorf(codes.NotFound, "container %q not found", containerID)
	}
	return status.Errorf(codes.NotFound, "process %q of container %q not found", execID, containerID)
}

// find answers the process an id pair names. The caller holds f.mu.
func (f *Fake) find(containerID, execID string) (*container, *process, error) {
	c, ok := f.containers[containerID]
	if !ok {
		return nil, nil, notFound(containerID, "")
	}
	if execID == "" {
		return c, c.proc, nil
	}
	p, ok := c.execs[execID]
	if !ok {
		return nil, nil, notFound(containerID, execID)
	}
	return c, p, nil
}

func (f *Fake) newProcess(stdio *v1alpha1.Stdio) *process {
	f.nextPID++
	return &process{status: v1alpha1.Status_STATUS_CREATED, pid: f.nextPID, stdio: stdio, done: make(chan struct{})}
}

// Info answers the versions the fake serves.
func (f *Fake) Info(context.Context, *v1alpha1.InfoRequest) (*v1alpha1.InfoResponse, error) {
	return &v1alpha1.InfoResponse{ApiVersions: f.versions, NodeAgentVersion: "shimapifake", Release: f.Release}, nil
}

// Create holds a new container, created and not started.
func (f *Fake) Create(_ context.Context, req *v1alpha1.CreateRequest) (*v1alpha1.CreateResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[req.GetContainerId()]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "container %q exists", req.GetContainerId())
	}
	if req.GetKind() == v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER {
		sandbox, ok := f.containers[req.GetSandboxId()]
		if !ok || sandbox.create.GetKind() != v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX {
			return nil, status.Errorf(codes.FailedPrecondition, "sandbox %q is not held", req.GetSandboxId())
		}
	}
	c := &container{create: proto.CloneOf(req), proc: f.newProcess(req.GetStdio()), execs: map[string]*process{}}
	f.containers[req.GetContainerId()] = c
	return &v1alpha1.CreateResponse{Pid: c.proc.pid}, nil
}

// Start runs a created process.
func (f *Fake) Start(_ context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, p, err := f.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	if req.GetExecId() != "" && c.proc.status != v1alpha1.Status_STATUS_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "container %q is %v", req.GetContainerId(), c.proc.status)
	}
	if p.status != v1alpha1.Status_STATUS_CREATED {
		return nil, status.Errorf(codes.FailedPrecondition, "process is %v, not created", p.status)
	}
	p.status = v1alpha1.Status_STATUS_RUNNING
	return &v1alpha1.StartResponse{Pid: p.pid}, nil
}

// Exec registers a process in a running container.
func (f *Fake) Exec(_ context.Context, req *v1alpha1.ExecRequest) (*v1alpha1.ExecResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, _, err := f.find(req.GetContainerId(), "")
	if err != nil {
		return nil, err
	}
	if c.proc.status != v1alpha1.Status_STATUS_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "container %q is %v", req.GetContainerId(), c.proc.status)
	}
	if _, ok := c.execs[req.GetExecId()]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "process %q of container %q exists", req.GetExecId(), req.GetContainerId())
	}
	p := f.newProcess(req.GetStdio())
	p.exec = proto.CloneOf(req)
	c.execs[req.GetExecId()] = p
	return &v1alpha1.ExecResponse{}, nil
}

// end stops a created or running process as the signal would. The caller
// holds f.mu.
func end(p *process, signal uint32) {
	if p.status == v1alpha1.Status_STATUS_STOPPED {
		return
	}
	p.status = v1alpha1.Status_STATUS_STOPPED
	p.exit = &v1alpha1.Exit{Status: 128 + signal, ExitedAt: timestamppb.New(time.Now())}
	close(p.done)
}

// Kill ends a created or running process, and with all every exec process of
// the container too.
func (f *Fake) Kill(_ context.Context, req *v1alpha1.KillRequest) (*v1alpha1.KillResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, p, err := f.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	if p.status == v1alpha1.Status_STATUS_STOPPED {
		return nil, status.Errorf(codes.NotFound, "process already finished")
	}
	end(p, req.GetSignal())
	if req.GetAll() {
		for _, e := range c.execs {
			end(e, req.GetSignal())
		}
	}
	return &v1alpha1.KillResponse{}, nil
}

// Wait answers once the process has exited.
func (f *Fake) Wait(ctx context.Context, req *v1alpha1.WaitRequest) (*v1alpha1.WaitResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	_, p, err := f.find(req.GetContainerId(), req.GetExecId())
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-p.done:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &v1alpha1.WaitResponse{Exit: proto.CloneOf(p.exit)}, nil
}

// State answers a process's status.
func (f *Fake) State(_ context.Context, req *v1alpha1.StateRequest) (*v1alpha1.StateResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, p, err := f.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	return &v1alpha1.StateResponse{
		Status: p.status,
		Pid:    p.pid,
		Exit:   proto.CloneOf(p.exit),
		Stdio:  proto.CloneOf(p.stdio),
		Bundle: c.create.GetBundle(),
	}, nil
}

// Delete removes a process that is not running; a container goes with its
// exec processes, and a sandbox only once no container names it.
func (f *Fake) Delete(_ context.Context, req *v1alpha1.DeleteRequest) (*v1alpha1.DeleteResponse, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, p, err := f.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	if p.status == v1alpha1.Status_STATUS_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "process is running")
	}
	if req.GetExecId() != "" {
		delete(c.execs, req.GetExecId())
		return &v1alpha1.DeleteResponse{Pid: p.pid, Exit: proto.CloneOf(p.exit)}, nil
	}
	for id, other := range f.containers {
		if id != req.GetContainerId() && other.create.GetSandboxId() == req.GetContainerId() {
			return nil, status.Errorf(codes.FailedPrecondition, "container %q still names sandbox %q", id, req.GetContainerId())
		}
	}
	for _, e := range c.execs {
		if e.status == v1alpha1.Status_STATUS_RUNNING {
			return nil, status.Errorf(codes.FailedPrecondition, "an exec process of container %q is running", req.GetContainerId())
		}
	}
	delete(f.containers, req.GetContainerId())
	return &v1alpha1.DeleteResponse{Pid: p.pid, Exit: proto.CloneOf(p.exit)}, nil
}

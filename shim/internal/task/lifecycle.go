package task

import (
	"context"
	"errors"
	"os"
	"time"

	eventstypes "github.com/containerd/containerd/api/events"
	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/shim/internal/forward"
)

// Create forwards a create with the bundle containerd made, keeps the
// handler's configuration in the bundle for a later delete action, and raises
// /tasks/create.
func (s *Service) Create(ctx context.Context, r *taskapi.CreateTaskRequest) (*taskapi.CreateTaskResponse, error) {
	if r.GetCheckpoint() != "" || r.GetParentCheckpoint() != "" {
		return nil, status.Error(codes.Unimplemented, "create: restoring a checkpoint is not part of the shim API")
	}
	fwd, err := s.connect(ctx, r.GetOptions())
	if err != nil {
		return nil, err
	}
	if err := saveBundleConfig(r.GetBundle(), s.config()); err != nil {
		return nil, err
	}
	rootfs := make([]forward.Mount, 0, len(r.GetRootfs()))
	for _, m := range r.GetRootfs() {
		rootfs = append(rootfs, forward.Mount{Type: m.GetType(), Source: m.GetSource(), Target: m.GetTarget(), Options: m.GetOptions()})
	}
	stdio := forward.Stdio{Stdin: r.GetStdin(), Stdout: r.GetStdout(), Stderr: r.GetStderr(), Terminal: r.GetTerminal()}
	pid, err := fwd.Create(ctx, forward.CreateTask{ID: r.GetID(), Bundle: r.GetBundle(), Rootfs: rootfs, Stdio: stdio})
	if err != nil {
		return nil, toStatus(err)
	}
	s.mu.Lock()
	s.containers[r.GetID()] = struct{}{}
	s.mu.Unlock()
	s.publish(&eventstypes.TaskCreate{
		ContainerID: r.GetID(),
		Bundle:      r.GetBundle(),
		Rootfs:      r.GetRootfs(),
		IO:          &eventstypes.TaskIO{Stdin: r.GetStdin(), Stdout: r.GetStdout(), Stderr: r.GetStderr(), Terminal: r.GetTerminal()},
		Pid:         pid,
	})
	return &taskapi.CreateTaskResponse{Pid: pid}, nil
}

func (s *Service) config() forward.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// Start forwards a start, raises /tasks/start or /tasks/exec-started, and
// watches the process so that its exit raises /tasks/exit.
func (s *Service) Start(ctx context.Context, r *taskapi.StartRequest) (*taskapi.StartResponse, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	s.openOutputs(ctx, execKey{r.GetID(), r.GetExecID()})
	pid, err := fwd.Start(ctx, r.GetID(), r.GetExecID())
	if err != nil {
		return nil, toStatus(err)
	}
	s.openInput(ctx, execKey{r.GetID(), r.GetExecID()})
	if r.GetExecID() == "" {
		s.publish(&eventstypes.TaskStart{ContainerID: r.GetID(), Pid: pid})
	} else {
		s.publish(&eventstypes.TaskExecStarted{ContainerID: r.GetID(), ExecID: r.GetExecID(), Pid: pid})
	}
	go s.watchExit(fwd, r.GetID(), r.GetExecID(), pid)
	return &taskapi.StartResponse{Pid: pid}, nil
}

// Delete forwards a delete and raises /tasks/delete for a container's own
// process; the shim stops counting the container as it answers. containerd
// closes the container's connection once this is answered, so the Waits on the
// container and its execs are answered first.
func (s *Service) Delete(ctx context.Context, r *taskapi.DeleteRequest) (*taskapi.DeleteResponse, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	pid, exit, err := fwd.Delete(ctx, r.GetID(), r.GetExecID())
	if err != nil {
		if r.GetExecID() == "" && errors.Is(err, forward.ErrNotFound) {
			// containerd takes this for a deleted container, as when another
			// Delete of it is held, and closes the connection too.
			s.awaitWaits(ctx, r.GetID())
		}
		return nil, toStatus(err)
	}
	s.closeStreams(execKey{r.GetID(), r.GetExecID()})
	resp := &taskapi.DeleteResponse{Pid: pid}
	if exit != nil {
		resp.ExitStatus, resp.ExitedAt = exit.Status, timestamppb.New(exit.At)
	}
	if r.GetExecID() == "" {
		s.publish(&eventstypes.TaskDelete{
			ContainerID: r.GetID(),
			Pid:         pid,
			ExitStatus:  resp.GetExitStatus(),
			ExitedAt:    resp.GetExitedAt(),
		})
		s.awaitWaits(ctx, r.GetID())
		s.mu.Lock()
		delete(s.containers, r.GetID())
		delete(s.waits, r.GetID())
		s.mu.Unlock()
	}
	return resp, nil
}

// Exec forwards the registration of a process, whose specification
// containerd passes as the OCI process object in JSON, and raises
// /tasks/exec-added.
func (s *Service) Exec(ctx context.Context, r *taskapi.ExecProcessRequest) (*emptypb.Empty, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	err = fwd.Exec(ctx, forward.ExecProcess{
		ContainerID: r.GetID(),
		ExecID:      r.GetExecID(),
		Spec:        r.GetSpec().GetValue(),
		Stdio:       forward.Stdio{Stdin: r.GetStdin(), Stdout: r.GetStdout(), Stderr: r.GetStderr(), Terminal: r.GetTerminal()},
	})
	if err != nil {
		return nil, toStatus(err)
	}
	s.keepStreams(execKey{r.GetID(), r.GetExecID()}, r.GetStdin(), r.GetStdout(), r.GetStderr())
	s.publish(&eventstypes.TaskExecAdded{ContainerID: r.GetID(), ExecID: r.GetExecID()})
	return &emptypb.Empty{}, nil
}

// Kill forwards a signal.
func (s *Service) Kill(ctx context.Context, r *taskapi.KillRequest) (*emptypb.Empty, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	if err := fwd.Kill(ctx, r.GetID(), r.GetExecID(), r.GetSignal(), r.GetAll()); err != nil {
		return nil, toStatus(err)
	}
	return &emptypb.Empty{}, nil
}

// Wait answers once the node agent says the process has exited. A node agent
// that cannot be reached, as while it restarts, is asked again until it
// answers, the caller gives up or the shim shuts down: containerd takes a
// failed Wait for the process's exit and deletes its task with a kill, which
// would end the VM the restart keeps (ADR 0118 item 2, ADR 0154 item 3).
func (s *Service) Wait(ctx context.Context, r *taskapi.WaitRequest) (*taskapi.WaitResponse, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	s.keepWait(ctx, r.GetID())
	for {
		exit, err := fwd.Wait(ctx, r.GetID(), r.GetExecID())
		if err == nil {
			return &taskapi.WaitResponse{ExitStatus: exit.Status, ExitedAt: timestamppb.New(exit.At)}, nil
		}
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		if !errors.Is(err, forward.ErrUnavailable) || !s.serving(fwd) {
			return nil, toStatus(err)
		}
		log.G(ctx).WithError(err).WithField("id", r.GetID()).WithField("exec", r.GetExecID()).Warn("wait for the process's exit: the node agent is away; asking again")
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-s.ctx.Done():
			return nil, toStatus(err)
		case <-time.After(retryWait):
		}
	}
}

// State answers the node agent's state of a process.
func (s *Service) State(ctx context.Context, r *taskapi.StateRequest) (*taskapi.StateResponse, error) {
	fwd, err := s.forwarder()
	if err != nil {
		return nil, err
	}
	st, err := fwd.State(ctx, r.GetID(), r.GetExecID())
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &taskapi.StateResponse{
		ID:       r.GetID(),
		ExecID:   r.GetExecID(),
		Bundle:   st.Bundle,
		Pid:      st.Pid,
		Status:   taskStatus(st.Status),
		Stdin:    st.Stdio.Stdin,
		Stdout:   st.Stdio.Stdout,
		Stderr:   st.Stdio.Stderr,
		Terminal: st.Stdio.Terminal,
	}
	if st.Exit != nil {
		resp.ExitStatus, resp.ExitedAt = st.Exit.Status, timestamppb.New(st.Exit.At)
	}
	return resp, nil
}

func taskStatus(s forward.Status) tasktypes.Status {
	switch s {
	case forward.StatusCreated:
		return tasktypes.Status_CREATED
	case forward.StatusRunning:
		return tasktypes.Status_RUNNING
	case forward.StatusStopped:
		return tasktypes.Status_STOPPED
	case forward.StatusPaused:
		return tasktypes.Status_PAUSED
	default:
		return tasktypes.Status_UNKNOWN
	}
}

// Connect answers the shim's pid and, once the container was created here,
// the pid the node agent gives its process.
func (s *Service) Connect(ctx context.Context, r *taskapi.ConnectRequest) (*taskapi.ConnectResponse, error) {
	resp := &taskapi.ConnectResponse{ShimPid: uint32(os.Getpid())}
	s.mu.Lock()
	fwd := s.fwd
	_, created := s.containers[r.GetID()]
	s.mu.Unlock()
	if fwd != nil && created {
		st, err := fwd.State(ctx, r.GetID(), "")
		if err != nil {
			return nil, toStatus(err)
		}
		resp.TaskPid = st.Pid
	}
	return resp, nil
}

// Shutdown exits the shim once it serves no container, closing its
// connection to the node agent. The connection is taken under s.mu, and the
// connection's close and the shim's shutdown run outside it, so neither
// waits on a call that holds it nor makes one wait on them.
func (s *Service) Shutdown(ctx context.Context, r *taskapi.ShutdownRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	if len(s.containers) > 0 {
		s.mu.Unlock()
		return &emptypb.Empty{}, nil
	}
	fwd := s.fwd
	s.fwd = nil
	s.mu.Unlock()
	if fwd != nil {
		_ = fwd.Close()
	}
	s.shutdown()
	return &emptypb.Empty{}, nil
}

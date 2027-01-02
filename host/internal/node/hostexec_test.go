package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// hostExecs runs the execs of a runtime API that need no terminal as processes of the machine the
// test runs on, each in a process group of its own, as a guest does.
type hostExecs struct {
	// runs answers why a machine runs no command now, or nil.
	runs func(machine string) error

	mu  sync.Mutex
	run map[string]*hostExec
}

type hostExec struct {
	req   *v1alpha2.ExecRequest
	group int
	stdin *os.File
	// writing is held by the one write of input under way.
	writing sync.Mutex

	// signals are those it was sent, guarded by the lock of hostExecs.
	signals []uint32

	mu      sync.Mutex
	changed chan struct{}
	chunks  []*v1alpha2.OutputChunk
	length  uint64
	taken   uint64
	closed  bool
	record  *v1alpha2.ExecRecord
}

const (
	// hostKept is how much output is kept, as the Guest Agent does of a command with a process group.
	hostKept      = 256 << 10
	hostInputWait = 200 * time.Millisecond
)

func newHostExecs(t *testing.T, runs func(string) error) *hostExecs {
	h := &hostExecs{runs: runs, run: map[string]*hostExec{}}
	t.Cleanup(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, e := range h.run {
			if e.group != 0 {
				_ = syscall.Kill(-e.group, syscall.SIGKILL)
			}
		}
	})
	return h
}

func (e *hostExec) tell(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
	close(e.changed)
	e.changed = make(chan struct{})
}

type hostStream struct {
	e      *hostExec
	stream v1alpha2.OutputStream
}

func (s hostStream) Write(data []byte) (int, error) {
	e := s.e
	e.tell(func() {
		e.chunks = append(e.chunks, &v1alpha2.OutputChunk{Stream: s.stream, Offset: e.length, Data: append([]byte(nil), data...)})
		e.length += uint64(len(data))
		for len(e.chunks) > 1 && e.length-e.chunks[1].GetOffset() >= hostKept {
			e.chunks = e.chunks[1:]
		}
	})
	return len(data), nil
}

func (h *hostExecs) find(id string) (*hostExec, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.run[id]; e != nil {
		return e, nil
	}
	return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec "+id)
}

func (h *hostExecs) Exec(req *v1alpha2.ExecRequest) (*v1alpha2.ExecResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.run[req.GetExecId()]; e != nil {
		if e.req.GetRequestId() != req.GetRequestId() {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "exec "+req.GetExecId()+" is another's")
		}
		return e.answer(), nil
	}
	if err := h.runs(req.GetMachineId()); err != nil {
		return nil, err
	}
	e := &hostExec{req: proto.CloneOf(req), changed: make(chan struct{})}
	h.run[req.GetExecId()] = e
	cmd := exec.Command(req.GetCommand()[0], req.GetCommand()[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = hostStream{e, v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT}, hostStream{e, v1alpha2.OutputStream_OUTPUT_STREAM_STDERR}
	cmd.Env = os.Environ()
	for name, value := range req.GetEnv() {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	if req.GetStdin() {
		read, write, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		defer read.Close()
		cmd.Stdin, e.stdin = read, write
	}
	if err := cmd.Start(); err != nil {
		e.record = &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: err.Error()}
		return e.answer(), nil
	}
	e.group = cmd.Process.Pid
	go func() {
		// Wait answers an error for a command that did not exit with 0, which the state tells.
		_ = cmd.Wait()
		status := cmd.ProcessState.Sys().(syscall.WaitStatus)
		record := &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: int32(status.ExitStatus())}
		if status.Signaled() {
			record.TermSignal, record.ExitCode = int32(status.Signal()), 0
		}
		e.tell(func() { e.record = record })
	}()
	return e.answer(), nil
}

func (e *hostExec) answer() *v1alpha2.ExecResponse {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.record != nil {
		return &v1alpha2.ExecResponse{Record: proto.CloneOf(e.record)}
	}
	return &v1alpha2.ExecResponse{Record: &v1alpha2.ExecRecord{ExecId: e.req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_STARTED}}
}

func (h *hostExecs) ReadExecOutput(req *v1alpha2.ReadExecOutputRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]) error {
	e, err := h.find(req.GetExecId())
	if err != nil {
		return err
	}
	for after := req.GetAfterOffset(); ; {
		e.mu.Lock()
		var next *v1alpha2.OutputChunk
		earliest := e.length
		if len(e.chunks) > 0 {
			earliest = e.chunks[0].GetOffset()
		}
		for _, c := range e.chunks {
			if after < c.GetOffset()+uint64(len(c.GetData())) {
				next = c
				break
			}
		}
		length, record, changed := e.length, e.record, e.changed
		e.mu.Unlock()
		switch {
		case after > length:
			return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the offset is beyond the output")
		case after < earliest:
			return v1alpha2.NewOutputGone("the output before it was dropped", earliest)
		case next != nil:
			skip := after - next.GetOffset()
			// As many bytes as fit a message of the runtime API.
			data := next.GetData()[skip:]
			if err := stream.Send(&v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Chunk{Chunk: &v1alpha2.OutputChunk{Stream: next.GetStream(), Offset: after, Data: data}}}); err != nil {
				return err
			}
			after += uint64(len(data))
		case record != nil:
			return stream.Send(&v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Record{Record: record}})
		default:
			select {
			case <-changed:
			case <-stream.Context().Done():
				return stream.Context().Err()
			}
		}
	}
}

func (h *hostExecs) SignalExec(_ context.Context, req *v1alpha2.SignalExecRequest) (*v1alpha2.SignalExecResponse, error) {
	e, err := h.find(req.GetExecId())
	if err != nil {
		return nil, err
	}
	if err := h.runs(req.GetMachineId()); err != nil {
		return nil, err
	}
	if e.group == 0 || errors.Is(syscall.Kill(-e.group, syscall.Signal(req.GetSignal())), syscall.ESRCH) {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the command has ended")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e.signals = append(e.signals, uint32(req.GetSignal()))
	return &v1alpha2.SignalExecResponse{}, nil
}

func (h *hostExecs) WriteExecInput(_ context.Context, req *v1alpha2.WriteExecInputRequest) (*v1alpha2.WriteExecInputResponse, error) {
	e, err := h.find(req.GetExecId())
	if err != nil {
		return nil, err
	}
	if err := h.runs(req.GetMachineId()); err != nil {
		return nil, err
	}
	e.writing.Lock()
	defer e.writing.Unlock()
	if e.stdin == nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the command takes no input")
	}
	if req.GetOffset() > e.taken {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the offset is beyond the input taken")
	}
	fresh := req.GetData()[min(e.taken-req.GetOffset(), uint64(len(req.GetData()))):]
	if e.closed && len(fresh) == 0 {
		return &v1alpha2.WriteExecInputResponse{AcceptedOffset: e.taken, Closed: true}, nil
	}
	if e.closed || e.answer().GetRecord().GetStatus() != v1alpha2.ExecStatus_EXEC_STATUS_STARTED {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the input is closed, or the command ended")
	}
	if len(fresh) > 0 {
		if err := e.stdin.SetWriteDeadline(time.Now().Add(hostInputWait)); err != nil {
			return nil, err
		}
		n, err := e.stdin.Write(fresh)
		e.taken += uint64(n)
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the command reads no more input")
		}
		fresh = fresh[n:]
	}
	if req.GetClose() && len(fresh) == 0 {
		e.closed = true
		_ = e.stdin.Close()
	}
	return &v1alpha2.WriteExecInputResponse{AcceptedOffset: e.taken, Closed: e.closed}, nil
}

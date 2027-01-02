package runtimeapifake

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The programs a Machine of the fake runs, by the first element of an exec's command: the ones
// runtimeapitest's Config.ExecPrefix reaches by name, whose contract it states. Any other command
// does not start, and its record says so. A program runs as the Machine's entrypoint would: in the
// environment of the image's config, the Machine's and the request's, later layers winning by
// name, in the request's working directory or else the Machine's, the image's or /, and as the
// request's user or else the Machine's, the image's or root.
const (
	ProgramEcho   = "echo"
	ProgramExit   = "exit"
	ProgramCopy   = "copy"
	ProgramWait   = "wait"
	ProgramGetenv = "getenv"
	ProgramCwd    = "cwd"
	ProgramID     = "id"
	ProgramPut    = "put"
	ProgramAppend = "append"
	ProgramCut    = "cut"
	ProgramMode   = "mode"
)

// AgentVersion is the Guest Agent version a Running Machine of the fake reports.
const AgentVersion = "runtimeapifake"

// featureTerminal is the Guest Agent feature a command on a terminal needs; the fake serves it.
const featureTerminal = "terminal/v1"

// featureProcessGroup is the feature a command with a process group of its own
// needs; the fake serves it.
const featureProcessGroup = "process-group/v1"

// featureWholeRead is the feature of a read that ends in a failure when the file
// changed; the fake serves it.
const featureWholeRead = "whole-read/v1"

// entrypointExec is the exec identifier of a Machine's own entrypoint.
const entrypointExec = "entrypoint"

// maxInputBytes is the most one Write exec input carries.
const maxInputBytes = 1 << 20

// guestExec is one command a Machine's guest was asked to run.
type guestExec struct {
	record  *v1alpha2.ExecRecord
	request string
	// asked is the request that started it, which a repeat must equal.
	asked   *v1alpha2.ExecRequest
	program string
	output  []byte
	chunks  []*v1alpha2.OutputChunk
	stdin   bool
	input   uint64
	closed  bool
	tty     bool
	timer   *time.Timer
}

func (e *guestExec) running() bool {
	return e.record.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_STARTED
}

// clone is the command as it is now, in another guest. A time limit does not go with it.
func (e *guestExec) clone() *guestExec {
	c := *e
	c.record, c.timer = proto.CloneOf(e.record), nil
	c.output, c.chunks = slices.Clone(e.output), slices.Clone(e.chunks)
	return &c
}

func (e *guestExec) emit(stream v1alpha2.OutputStream, data []byte) {
	if e.tty {
		stream = v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT
	}
	e.chunks = append(e.chunks, &v1alpha2.OutputChunk{Stream: stream, Offset: uint64(len(e.output)), Data: data})
	e.output = append(e.output, data...)
}

// end records the command's end. A running timer stops.
func (e *guestExec) end(exitCode, signal int32, timedOut bool) {
	if e.timer != nil {
		e.timer.Stop()
	}
	e.record.Status = v1alpha2.ExecStatus_EXEC_STATUS_EXITED
	e.record.ExitCode, e.record.TermSignal, e.record.TimedOut = exitCode, signal, timedOut
	e.record.EndedAt = timestampOf(time.Now())
}

// cutShort ends every command of the Machine that still runs, as a Machine that stops does.
// s.mu is held.
func (m *machine) cutShort(reason string) {
	for _, sc := range m.scopes() {
		for _, e := range sc.execs {
			if e.running() {
				if e.timer != nil {
					e.timer.Stop()
				}
				e.record.Status, e.record.Reason = v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT, reason
			}
		}
	}
}

func checkTerminal(size *v1alpha2.TerminalSize) error {
	if size.GetRows() < 1 || size.GetRows() > 65535 || size.GetColumns() < 1 || size.GetColumns() > 65535 {
		return invalid("a terminal size is 1 to 65535 rows and columns")
	}
	return nil
}

// runningGuest returns a Running Machine and the root a call reaches: the guest's, or the
// container's, which must be Running too. s.mu is held.
func (s *Server) runningGuest(id, container string) (*machine, *guestScope, error) {
	m, err := s.lookup(id)
	if err != nil {
		return nil, nil, err
	}
	if m.pb.GetOsBoot() != nil {
		return nil, nil, osFormRefusal(m)
	}
	if err := m.checkContainerField(container); err != nil {
		return nil, nil, err
	}
	if m.pb.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return nil, nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" is not Running")
	}
	sc, err := m.scope(container)
	if err != nil {
		return nil, nil, err
	}
	if c := m.containers[container]; c != nil && c.pb.GetState() != v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
		return nil, nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container "+container+" of Machine "+id+" is not running")
	}
	return m, sc, nil
}

// execOf returns the exec record of a root of a Machine. s.mu is held.
func execOf(m *machine, sc *guestScope, exec string) (*guestExec, error) {
	e, ok := sc.execs[exec]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "Machine "+m.pb.GetId()+" has no exec "+exec+" in the root the call names")
	}
	return e, nil
}

// Exec implements v1alpha2.RuntimeServiceServer.
func (s *Server) Exec(_ context.Context, req *v1alpha2.ExecRequest) (*v1alpha2.ExecResponse, error) {
	switch {
	case req.GetExecId() == "" || req.GetExecId() == entrypointExec:
		return nil, invalid("the exec identifier is empty or entrypoint")
	case strings.HasPrefix(req.GetExecId(), "service/"):
		return nil, invalid("an exec identifier starting service/ names a plugin's service")
	case len(req.GetCommand()) == 0:
		return nil, invalid("the command is empty")
	}
	if req.GetTerminal() != nil {
		if err := checkTerminal(req.GetTerminal()); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sc, err := s.runningGuest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	if e, ok := sc.execs[req.GetExecId()]; ok {
		if e.request != req.GetRequestId() || !proto.Equal(e.asked, req) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "exec "+req.GetExecId()+" exists with another request ID or other parameters")
		}
		return &v1alpha2.ExecResponse{Record: proto.CloneOf(e.record)}, nil
	}
	e := &guestExec{
		record:  &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_STARTED},
		request: req.GetRequestId(), asked: proto.CloneOf(req), stdin: req.GetStdin(), tty: req.GetTerminal() != nil,
	}
	run, err := s.execRun(sc, req)
	if err != nil {
		return nil, err
	}
	if reason := s.startProgram(sc, e, req, run); reason != "" {
		e.record = &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: reason}
	}
	sc.execs[req.GetExecId()] = e
	return &v1alpha2.ExecResponse{Record: proto.CloneOf(e.record)}, nil
}

// execRun is how a command of the Machine runs: its environment, working directory and user, as
// the guest layers them. A user that does not resolve is not found. s.mu is held.
type execRun struct {
	env        map[string]string
	workingDir string
	uid, gid   uint32
}

func (s *Server) execRun(sc *guestScope, req *v1alpha2.ExecRequest) (execRun, error) {
	image := s.imageConfigs[sc.imageDigest]
	env := maps.Clone(image.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, sc.env)
	maps.Copy(env, req.GetEnv())
	user := cmp.Or(req.GetUser(), sc.user, image.User)
	uid, gid, err := resolveUser(user)
	if err != nil {
		return execRun{}, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the user "+strconv.Quote(user)+" does not resolve in the guest")
	}
	return execRun{env: env, workingDir: cmp.Or(req.GetWorkingDir(), sc.workingDir, image.WorkingDir, "/"), uid: uid, gid: gid}, nil
}

// envOf is an environment as a map, later entries winning.
func envOf(vars []*v1alpha2.EnvVar) map[string]string {
	env := make(map[string]string, len(vars))
	for _, v := range vars {
		env[v.GetName()] = v.GetValue()
	}
	return env
}

// startProgram starts the program the command names, or answers why it does not start. s.mu is
// held.
func (s *Server) startProgram(sc *guestScope, e *guestExec, req *v1alpha2.ExecRequest, run execRun) string {
	name, args := req.GetCommand()[0], req.GetCommand()[1:]
	switch name {
	case ProgramEcho:
		e.emit(v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, []byte(strings.Join(args, " ")+"\n"))
		e.end(0, 0, false)
	case ProgramExit:
		if len(args) != 1 {
			return "exit takes one argument, the code"
		}
		code, err := strconv.ParseInt(args[0], 10, 32)
		if err != nil {
			return "exit: " + err.Error()
		}
		e.end(int32(code), 0, false)
	case ProgramGetenv:
		if len(args) != 1 {
			return "getenv takes one argument, the variable's name"
		}
		value, ok := run.env[args[0]]
		if !ok {
			e.end(1, 0, false)
			break
		}
		e.emit(v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, []byte(value+"\n"))
		e.end(0, 0, false)
	case ProgramCwd:
		e.emit(v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, []byte(run.workingDir+"\n"))
		e.end(0, 0, false)
	case ProgramID:
		e.emit(v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, fmt.Appendf(nil, "uid=%d gid=%d\n", run.uid, run.gid))
		e.end(0, 0, false)
	case ProgramPut, ProgramAppend, ProgramCut, ProgramMode:
		code := int32(0)
		if len(args) < 2 || sc.files.files[args[0]] == nil || !sc.files.files[args[0]].change(name, args[1:]) {
			code = 2
		}
		e.end(code, 0, false)
	case ProgramCopy, ProgramWait:
		e.program = name
		if limit := req.GetTimeoutSeconds(); limit > 0 {
			e.timer = time.AfterFunc(time.Duration(limit)*time.Second, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if e.running() {
					e.end(0, 9, true)
				}
			})
		}
	default:
		return "no program " + strconv.Quote(name) + " in the guest"
	}
	return ""
}

// ReadExecOutput implements v1alpha2.RuntimeServiceServer: what the command printed after the
// offset, or its last tail_bytes, then its final record once it has ended. A read of a command
// that runs ends at what it has printed so far, and the client reads again from there.
func (s *Server) ReadExecOutput(req *v1alpha2.ReadExecOutputRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]) error {
	switch {
	case req.GetExecId() == "":
		return invalid("the exec identifier is empty")
	case req.GetTailBytes() != 0 && req.GetAfterOffset() != 0:
		return invalid("tail_bytes and a non-zero after_offset are both set")
	}
	s.mu.Lock()
	m, err := s.lookup(req.GetMachineId())
	var e *guestExec
	if err == nil {
		err = m.checkContainerField(req.GetContainer())
	}
	if err == nil {
		var sc *guestScope
		if sc, err = m.scope(req.GetContainer()); err == nil {
			e, err = execOf(m, sc, req.GetExecId())
		}
	}
	if err == nil && e.running() && m.pb.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		err = fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+req.GetMachineId()+" is not Running")
	}
	var parts []*v1alpha2.ReadExecOutputResponse
	if err == nil {
		after := req.GetAfterOffset()
		if tail := req.GetTailBytes(); tail > 0 {
			after = uint64(len(e.output)) - min(tail, uint64(len(e.output)))
		}
		for _, c := range e.chunks {
			end := c.GetOffset() + uint64(len(c.GetData()))
			if end <= after {
				continue
			}
			c = proto.CloneOf(c)
			if c.GetOffset() < after {
				c.Data, c.Offset = c.GetData()[after-c.GetOffset():], after
			}
			parts = append(parts, &v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Chunk{Chunk: c}})
		}
		if !e.running() {
			parts = append(parts, &v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Record{Record: proto.CloneOf(e.record)}})
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, p := range parts {
		if err := stream.Send(p); err != nil {
			return err
		}
	}
	return nil
}

// SignalExec implements v1alpha2.RuntimeServiceServer. SIGHUP, SIGINT, SIGQUIT, SIGKILL and
// SIGTERM end a program that runs; another signal is delivered and changes nothing. The
// entrypoint, which the fake runs no program for, takes any signal and changes nothing.
func (s *Server) SignalExec(_ context.Context, req *v1alpha2.SignalExecRequest) (*v1alpha2.SignalExecResponse, error) {
	if req.GetSignal() < 1 || req.GetSignal() > 64 {
		return nil, invalid("the signal " + strconv.Itoa(int(req.GetSignal())) + " is not a Linux signal")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, sc, err := s.runningGuest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	if req.GetExecId() == entrypointExec && req.GetContainer() == "" {
		if m.pb.GetPod() != nil {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the guest's root of Machine "+m.pb.GetId()+" has no entrypoint")
		}
		return &v1alpha2.SignalExecResponse{}, nil
	}
	e, err := execOf(m, sc, req.GetExecId())
	if err != nil {
		return nil, err
	}
	if !e.running() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec "+req.GetExecId()+" has ended")
	}
	switch req.GetSignal() {
	case 1, 2, 3, 9, 15:
		e.end(0, req.GetSignal(), false)
	}
	m.settleContainers(s.now())
	return &v1alpha2.SignalExecResponse{}, nil
}

// WriteExecInput implements v1alpha2.RuntimeServiceServer.
func (s *Server) WriteExecInput(_ context.Context, req *v1alpha2.WriteExecInputRequest) (*v1alpha2.WriteExecInputResponse, error) {
	if len(req.GetData()) > maxInputBytes {
		return nil, invalid("a write of exec input carries at most 1 MiB")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, sc, err := s.runningGuest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	e, err := execOf(m, sc, req.GetExecId())
	if err != nil {
		return nil, err
	}
	defer m.settleContainers(s.now())
	switch {
	case !e.stdin && !e.tty, !e.running():
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec "+req.GetExecId()+" takes no input or has ended")
	case req.GetOffset() > e.input:
		return nil, invalid("the offset is past the length taken")
	}
	fresh := req.GetData()[min(e.input-req.GetOffset(), uint64(len(req.GetData()))):]
	if e.closed && len(fresh) > 0 {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the input of exec "+req.GetExecId()+" is closed")
	}
	e.input += uint64(len(fresh))
	e.closed = e.closed || req.GetClose()
	if e.program == ProgramCopy {
		if len(fresh) > 0 {
			e.emit(v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, append([]byte(nil), fresh...))
		}
		if e.closed && !e.tty {
			e.end(0, 0, false)
		}
	}
	return &v1alpha2.WriteExecInputResponse{AcceptedOffset: e.input, Closed: e.closed}, nil
}

// ResizeTerminal implements v1alpha2.RuntimeServiceServer.
func (s *Server) ResizeTerminal(_ context.Context, req *v1alpha2.ResizeTerminalRequest) (*v1alpha2.ResizeTerminalResponse, error) {
	if req.GetExecId() == entrypointExec && req.GetContainer() == "" {
		return nil, invalid("the entrypoint has no terminal to resize")
	}
	if err := checkTerminal(req.GetSize()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, sc, err := s.runningGuest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	e, err := execOf(m, sc, req.GetExecId())
	if err != nil {
		return nil, err
	}
	if !e.tty || !e.running() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec "+req.GetExecId()+" runs on no terminal or has ended")
	}
	return &v1alpha2.ResizeTerminalResponse{}, nil
}

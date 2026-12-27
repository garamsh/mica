package runtimeapitest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// terminalFeature is the Guest Agent feature a command on a terminal needs.
const terminalFeature = "terminal/v1"

const processGroupFeature = "process-group/v1"

// Exec checks exec and its companions on a Running Machine, with the programs Config.ExecPrefix
// reaches: a command's output is read apart from its start, by offset and by tail_bytes, with its
// final record once it ends; a repeated request ID runs nothing twice; an input is written by
// offset and closed; a held command waits for a late reader, which gets every byte; a signal ends a command and is refused once it has ended; a time limit ends
// one with SIGKILL; a command that cannot start says so in its record; on a Machine whose agent
// serves terminal/v1 a command runs on a terminal that a resize reaches; an empty exec identifier
// is rejected; and a Created Machine refuses an exec.
func Exec(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-exec")
	r.create(id)
	_, err := r.c.Exec(r.ctx(), r.execRequest(id, "on-created", r.program("echo", "x")))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec on a Created Machine")
	running := r.start(id)
	_, err = r.c.Exec(r.ctx(), r.execRequest(id, "", r.program("echo", "x")))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "exec with an empty exec identifier")

	t.Run("output", func(t *testing.T) {
		req := r.execRequest(id, r.name("echo"), r.program("echo", "hello", "conformance"))
		first, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err, "exec")
		assert.Equal(t, req.GetExecId(), first.GetRecord().GetExecId(), "the record names the exec")
		assert.Contains(t, []v1alpha2.ExecStatus{v1alpha2.ExecStatus_EXEC_STATUS_STARTED, v1alpha2.ExecStatus_EXEC_STATUS_EXITED}, first.GetRecord().GetStatus(), "a command that starts")
		out, chunks, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, "hello conformance\n", string(out), "the output, once")
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String())
		assert.Zero(t, record.GetExitCode())
		var at uint64
		for _, c := range chunks {
			assert.Equal(t, at, c.GetOffset(), "each chunk's offset is where it starts in the output")
			assert.Equal(t, v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT.String(), c.GetStream().String())
			at += uint64(len(c.GetData()))
		}

		again, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err, "the same request again")
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), again.GetRecord().GetStatus().String(), "the same exec record, now final")
		out, _, _ = r.readExec(id, req.GetExecId())
		assert.Equal(t, "hello conformance\n", string(out), "a repeat runs the command no second time")

		out, _ = r.readExecFrom(id, req.GetExecId(), 6, 0)
		assert.Equal(t, "conformance\n", string(out), "a read after an offset")
		out, _ = r.readExecFrom(id, req.GetExecId(), 0, 5)
		assert.Equal(t, "ance\n", string(out), "a read of the last 5 bytes")
		_, err = r.readExecFrom(id, req.GetExecId(), 6, 5)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a read with an offset and tail_bytes")
		_, err = r.readExecFrom(id, r.name("unknown"), 0, 0)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a read of an exec the Machine has no record of")

		_, err = r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: req.GetExecId(), Data: []byte("x")})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "input to an exec started with none")
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: req.GetExecId(), Signal: 15})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a signal to a command that has ended")
	})

	t.Run("exit code", func(t *testing.T) {
		req := r.execRequest(id, r.name("exit"), r.program("exit", "3"))
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		_, _, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String())
		assert.Equal(t, int32(3), record.GetExitCode())
	})

	t.Run("not started", func(t *testing.T) {
		req := r.execRequest(id, r.name("missing"), []string{"/conformance-no-such-program"})
		resp, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err, "a command that cannot start is an exec record, not a refusal")
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED.String(), resp.GetRecord().GetStatus().String())
		assert.NotEmpty(t, resp.GetRecord().GetReason(), "the record says why")
	})

	t.Run("input", func(t *testing.T) {
		req := r.execRequest(id, r.name("copy"), r.program("copy"))
		req.Stdin = true
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		write := func(offset uint64, data string, closeInput bool) (*v1alpha2.WriteExecInputResponse, error) {
			return r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: req.GetExecId(), Offset: offset, Data: []byte(data), Close: closeInput})
		}
		got, err := write(0, "abc", false)
		require.NoError(t, err)
		assert.Equal(t, uint64(3), got.GetAcceptedOffset())
		got, err = write(0, "abcdef", false)
		require.NoError(t, err, "a write from an offset already taken")
		assert.Equal(t, uint64(6), got.GetAcceptedOffset(), "the bytes below the length taken are taken once")
		_, err = write(10, "x", false)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a write past the length taken")
		got, err = write(6, "", true)
		require.NoError(t, err, "close the input")
		assert.True(t, got.GetClosed())
		out, _, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, "abcdef", string(out), "the command took each byte once")
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String(), "the command ended at the end of its input")

		waiting := r.execRequest(id, r.name("wait-input"), r.program("wait"))
		waiting.Stdin = true
		_, err = r.c.Exec(r.ctx(), waiting)
		require.NoError(t, err)
		closeInput := &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: waiting.GetExecId(), Data: []byte("z"), Close: true}
		first, err := r.c.WriteExecInput(r.ctx(), closeInput)
		require.NoError(t, err, "write and close")
		again, err := r.c.WriteExecInput(r.ctx(), closeInput)
		require.NoError(t, err, "the same write and close again")
		assert.Equal(t, first.GetAcceptedOffset(), again.GetAcceptedOffset(), "a repeat of the close is the same answer")
		assert.True(t, again.GetClosed())
		_, err = r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: waiting.GetExecId(), Offset: 1, Data: []byte("more")})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a write to a closed input")
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: waiting.GetExecId(), Signal: 9})
		require.NoError(t, err)
	})

	t.Run("signal", func(t *testing.T) {
		req := r.execRequest(id, r.name("wait"), r.program("wait"))
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: req.GetExecId(), Signal: 999})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a number that is not a signal")
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: r.name("unknown"), Signal: 15})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a signal to an exec the Machine has no record of")
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: req.GetExecId(), Signal: 15})
		require.NoError(t, err, "SIGTERM")
		_, _, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, int32(15), record.GetTermSignal(), "the command ended by the signal")
		assert.False(t, record.GetTimedOut())
	})

	t.Run("held output", func(t *testing.T) {
		require.GreaterOrEqual(t, r.info().GetRelease(), uint32(17), "hold_output is release 17")
		req := r.execRequest(id, r.name("held"), r.program("copy"))
		req.Stdin, req.HoldOutput = true, true
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		// Several times what a Guest Agent keeps of a command's output by default.
		var want []byte
		for n := 0; len(want) < 40<<20; n++ {
			want = strconv.AppendInt(want, int64(n), 10)
			want = append(want, '\n')
		}
		written := make(chan error, 1)
		go func() {
			var at uint64
			for {
				end := min(at+1<<20, uint64(len(want)))
				in, err := r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: req.GetExecId(), Offset: at, Data: want[at:end], Close: end == uint64(len(want))})
				if err != nil || in.GetClosed() {
					written <- err
					return
				}
				at = in.GetAcceptedOffset()
			}
		}()
		// The reader comes late, when a command that is not held has lost output.
		time.Sleep(2 * time.Second)
		out, _, record := r.readExec(id, req.GetExecId())
		require.NoError(t, <-written, "write the input")
		assert.True(t, bytes.Equal(want, out), "every byte in order: %d of %d", len(out), len(want))
		assert.Zero(t, record.GetExitCode())
	})

	t.Run("process group", func(t *testing.T) {
		require.GreaterOrEqual(t, r.info().GetRelease(), uint32(20), "process_group is release 20")
		req := r.execRequest(id, r.name("group"), r.program("wait"))
		req.ProcessGroup = true
		_, err := r.c.Exec(r.ctx(), req)
		if !slices.Contains(running.GetGuestAgent().GetFeatures(), processGroupFeature) {
			r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a process group from an agent without process-group/v1")
			return
		}
		require.NoError(t, err)
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: req.GetExecId(), Signal: 15})
		require.NoError(t, err, "SIGTERM")
		_, _, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, int32(15), record.GetTermSignal(), "the command ended by the signal")
	})

	t.Run("time limit", func(t *testing.T) {
		req := r.execRequest(id, r.name("limit"), r.program("wait"))
		req.TimeoutSeconds = 1
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		_, _, record := r.readExec(id, req.GetExecId())
		assert.True(t, record.GetTimedOut(), "the record says the limit ended it")
		assert.Equal(t, int32(9), record.GetTermSignal(), "ended with SIGKILL")
	})

	t.Run("terminal", func(t *testing.T) {
		if !slices.Contains(running.GetGuestAgent().GetFeatures(), terminalFeature) {
			req := r.execRequest(id, r.name("tty"), r.program("wait"))
			req.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
			_, err := r.c.Exec(r.ctx(), req)
			r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a terminal from an agent without terminal/v1")
			return
		}
		req := r.execRequest(id, r.name("tty"), r.program("copy"))
		req.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
		_, err := r.c.Exec(r.ctx(), req)
		require.NoError(t, err)
		resize := func(exec string, rows, columns uint32) error {
			_, err := r.c.ResizeTerminal(r.ctx(), &v1alpha2.ResizeTerminalRequest{MachineId: id, ExecId: exec, Size: &v1alpha2.TerminalSize{Rows: rows, Columns: columns}})
			return err
		}
		require.NoError(t, resize(req.GetExecId(), 30, 100), "resize the terminal")
		require.NoError(t, resize(req.GetExecId(), 30, 100), "the same size again")
		r.kind(resize(req.GetExecId(), 0, 100), v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a size of 0 rows")
		r.kind(resize("entrypoint", 30, 100), v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a resize of the entrypoint")
		r.kind(resize(r.name("unknown"), 30, 100), v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a resize of an exec the Machine has no record of")
		_, err = r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: id, ExecId: req.GetExecId(), Data: []byte("typed\n")})
		require.NoError(t, err, "a command on a terminal takes input")
		assert.Contains(t, string(r.readExecUntil(id, req.GetExecId(), "typed")), "typed",
			"what was typed comes back on the terminal")
		_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: id, ExecId: req.GetExecId(), Signal: 9})
		require.NoError(t, err)
		_, _, record := r.readExec(id, req.GetExecId())
		assert.Equal(t, int32(9), record.GetTermSignal())
		r.kind(resize(req.GetExecId(), 30, 100), v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a resize of a command that has ended")
	})
}

// program is a command of the program Config.ExecPrefix reaches by name.
func (r *run) program(name string, args ...string) []string {
	return append(append(slices.Clone(r.cfg.ExecPrefix), name), args...)
}

func (r *run) execRequest(id, exec string, command []string) *v1alpha2.ExecRequest {
	return &v1alpha2.ExecRequest{MachineId: id, ExecId: exec, RequestId: "req-" + exec, Command: command}
}

func (r *run) timeout() time.Duration {
	if r.cfg.Timeout == 0 {
		return 5 * time.Minute
	}
	return r.cfg.Timeout
}

// readExecFrom reads an exec's output once, from the offset or the tail, and answers the bytes.
func (r *run) readExecFrom(id, exec string, after, tail uint64) ([]byte, error) {
	out, _, _, err := r.readExecOnce(id, exec, after, tail)
	return out, err
}

// readExecUntil follows a running exec's output from its start until it holds want, the command
// ends or the timeout passes, and answers what it read. The stream of a running command does not
// end, so a read of it that waits for the end never returns while the command runs.
func (r *run) readExecUntil(id, exec, want string) []byte {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout())
	defer cancel()
	stream, err := r.c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: id, ExecId: exec})
	require.NoError(r.t, err, "follow the output of %s", exec)
	var out []byte
	for !strings.Contains(string(out), want) {
		msg, err := stream.Recv()
		if err != nil {
			break
		}
		out = append(out, msg.GetChunk().GetData()...)
	}
	return out
}

// readExecOnce reads what the node holds of an exec's output after the offset, or of its tail,
// and the final record if the command has ended.
func (r *run) readExecOnce(id, exec string, after, tail uint64) ([]byte, []*v1alpha2.OutputChunk, *v1alpha2.ExecRecord, error) {
	stream, err := r.c.ReadExecOutput(r.ctx(), &v1alpha2.ReadExecOutputRequest{MachineId: id, ExecId: exec, AfterOffset: after, TailBytes: tail})
	if err != nil {
		return nil, nil, nil, err
	}
	var out []byte
	var chunks []*v1alpha2.OutputChunk
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, chunks, nil, nil
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if c := msg.GetChunk(); c != nil {
			// A chunk may start before the offset: what it holds from the offset on is new.
			data := c.GetData()
			if c.GetOffset() < after {
				data = data[min(after-c.GetOffset(), uint64(len(data))):]
			}
			out = append(out, data...)
			chunks = append(chunks, c)
		}
		if rec := msg.GetRecord(); rec != nil {
			return out, chunks, rec, nil
		}
	}
}

// readExec reads an exec's whole output, resuming after the last offset read until the read ends
// with the final record.
func (r *run) readExec(id, exec string) ([]byte, []*v1alpha2.OutputChunk, *v1alpha2.ExecRecord) {
	r.t.Helper()
	var out []byte
	var chunks []*v1alpha2.OutputChunk
	deadline := time.Now().Add(r.timeout())
	for {
		got, more, record, err := r.readExecOnce(id, exec, uint64(len(out)), 0)
		require.NoError(r.t, err, "read the output of %s", exec)
		out = append(out, got...)
		chunks = append(chunks, more...)
		if record != nil {
			return out, chunks, record
		}
		require.True(r.t, time.Now().Before(deadline), "the command %s ends", exec)
		time.Sleep(50 * time.Millisecond)
	}
}

// ExecDefaults checks how an exec runs as the Machine's entrypoint is run (RA-114, and RA-101's
// environment, working directory and user), with the programs Config.ExecPrefix reaches: the
// environment is the image's, then the Machine's, then the request's, later layers winning by
// name; an empty working directory and user are the Machine's, and a request's replaces them; a
// user that does not resolve in the guest is not found; and the same exec identifier with another
// user is a conflict.
func ExecDefaults(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotEmpty(t, cfg.ImageEnv, "Config.ImageEnv is required")
	r.arm()
	name := slices.Sorted(maps.Keys(cfg.ImageEnv))[0]

	plain := r.name("conf-exec-image")
	r.create(plain)
	r.start(plain)
	assert.Equal(t, cfg.ImageEnv[name]+"\n", r.execOutput(plain, r.execRequest(plain, r.name("getenv"), r.program("getenv", name))),
		"a Machine that sets no environment runs an exec with the image's")

	id := r.name("conf-exec-machine")
	req := r.request(id)
	req.Env = []*v1alpha2.EnvVar{{Name: name, Value: "from-machine"}, {Name: "CONF_MACHINE", Value: "from-machine"}, {Name: "CONF_REQUEST", Value: "from-machine"}}
	req.WorkingDir = "/tmp"
	req.User = "1000:1000"
	_, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s", id)
	t.Cleanup(func() { r.remove(id) })
	r.start(id)

	getenv := func(variable string, env map[string]string) string {
		exec := r.execRequest(id, r.name("getenv"), r.program("getenv", variable))
		exec.Env = env
		return r.execOutput(id, exec)
	}
	assert.Equal(t, "from-machine\n", getenv(name, nil), "the Machine's environment over the image's")
	assert.Equal(t, "from-machine\n", getenv("CONF_MACHINE", map[string]string{"CONF_OTHER": "x"}), "a request's environment keeps the Machine's names it does not set")
	assert.Equal(t, "from-request\n", getenv("CONF_REQUEST", map[string]string{"CONF_REQUEST": "from-request"}), "the request's environment over the Machine's")

	assert.Equal(t, "/tmp\n", r.execOutput(id, r.execRequest(id, r.name("cwd"), r.program("cwd"))), "an empty working directory is the Machine's")
	cwd := r.execRequest(id, r.name("cwd"), r.program("cwd"))
	cwd.WorkingDir = "/"
	assert.Equal(t, "/\n", r.execOutput(id, cwd), "a request's working directory replaces the Machine's")

	assert.Equal(t, "uid=1000 gid=1000\n", r.execOutput(id, r.execRequest(id, r.name("id"), r.program("id"))), "an empty user is the Machine's")
	as := r.execRequest(id, r.name("id"), r.program("id"))
	as.User = "2000:3000"
	assert.Equal(t, "uid=2000 gid=3000\n", r.execOutput(id, as), "a request's user replaces the Machine's")
	other := r.execRequest(id, as.GetExecId(), as.GetCommand())
	other.User = "0:0"
	_, err = r.c.Exec(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same exec identifier and request ID with another user")

	unknown := r.execRequest(id, r.name("no-user"), r.program("id"))
	unknown.User = "conformance-no-such-user"
	_, err = r.c.Exec(r.ctx(), unknown)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "an exec as a user that does not resolve in the guest")
}

// execOutput runs the exec, requires it to exit 0, and answers its output.
func (r *run) execOutput(id string, req *v1alpha2.ExecRequest) string {
	r.t.Helper()
	_, err := r.c.Exec(r.ctx(), req)
	require.NoError(r.t, err, "exec %v", req.GetCommand())
	out, _, record := r.readExec(id, req.GetExecId())
	require.Equal(r.t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String(), "exec %v: %s", req.GetCommand(), record.GetReason())
	require.Zero(r.t, record.GetExitCode(), "exec %v exits 0", req.GetCommand())
	return string(out)
}

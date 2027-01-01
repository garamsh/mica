package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The programs a Guest runs once RunsPrograms is called, by the first element
// of an exec's command. They are the commands the runtime API's conformance
// test names in its Config, whose ExecPrefix states their contract, so the
// daemon in process runs its exec scenarios.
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

// RunsPrograms makes every later Exec run its command as one of the programs
// above, and refuse to start any other command, with a record saying so,
// instead of starting it and leaving it to a test to end with Finish. A program
// that runs is ended by SIGHUP, SIGINT, SIGQUIT, SIGKILL or SIGTERM, recorded
// as that signal, and by the command's time limit, recorded as the guest ends
// a command at its limit. A program runs as the Guest Agent runs a command
// (guest.md): in the environment of the Machine's last boot description
// under the exec's, in the exec's working directory or else the entrypoint's,
// and as the exec's user or else the entrypoint's, which resolvedUser
// resolves; an exec whose user does not resolve is machine.ErrExecAbsent, as
// the agent's not-found is, and starts nothing.
func (g *Guest) RunsPrograms() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.programs = true
}

// programRun is how a program runs: its environment, working directory and
// user.
type programRun struct {
	env        map[string]string
	workingDir string
	ids        machine.IDs
}

// runOf layers the exec over the Machine's last boot description, as the
// Guest Agent does. g.mu is held.
func (g *Guest) runOf(ctx context.Context, id machine.MachineID, spec machine.ExecSpec) (programRun, error) {
	var boot machine.GuestBoot
	if name := machine.ContainerOf(ctx); name != "" {
		// A container's command runs in the environment, working directory
		// and user its creation gave it, which a restored guest that holds no
		// record of the container leaves empty.
		if c := g.containers[id][name]; c != nil {
			boot.Run = machine.ExecSpec{Env: c.spec.Run.Env, WorkingDir: c.spec.Run.WorkingDir}
			boot.User = c.spec.Run.User
		}
	} else if boots := g.boots[id]; len(boots) > 0 {
		boot = boots[len(boots)-1]
	}
	env := maps.Clone(boot.Run.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, spec.Env)
	user := cmp.Or(spec.User, boot.User)
	ids := resolvedUser(user)
	if ids == nil {
		return programRun{}, fmt.Errorf("%w: no user %q in the guest", machine.ErrExecAbsent, user)
	}
	return programRun{env: env, workingDir: cmp.Or(spec.WorkingDir, boot.Run.WorkingDir, "/"), ids: *ids}, nil
}

// startProgram starts the program the new exec's command names, or answers why
// it does not start. g.mu is held.
func (g *Guest) startProgram(id machine.MachineID, e *guestExec, spec machine.ExecSpec, run programRun) string {
	if len(spec.Command) == 0 {
		return "the command is empty"
	}
	name, args := spec.Command[0], spec.Command[1:]
	switch name {
	case ProgramEcho:
		g.emit(e, machine.OutputStdout, strings.Join(args, " ")+"\n")
		e.record.Status = machine.ExecExited
	case ProgramExit:
		if len(args) != 1 {
			return "exit takes one argument, the code"
		}
		code, err := strconv.ParseInt(args[0], 10, 32)
		if err != nil {
			return "exit: " + err.Error()
		}
		e.record.Status, e.record.ExitCode = machine.ExecExited, int32(code)
	case ProgramGetenv:
		if len(args) != 1 {
			return "getenv takes one argument, the variable's name"
		}
		value, ok := run.env[args[0]]
		if !ok {
			e.record.Status, e.record.ExitCode = machine.ExecExited, 1
			break
		}
		g.emit(e, machine.OutputStdout, value+"\n")
		e.record.Status = machine.ExecExited
	case ProgramCwd:
		g.emit(e, machine.OutputStdout, run.workingDir+"\n")
		e.record.Status = machine.ExecExited
	case ProgramID:
		g.emit(e, machine.OutputStdout, fmt.Sprintf("uid=%d gid=%d\n", run.ids.UID, run.ids.GID))
		e.record.Status = machine.ExecExited
	case ProgramPut, ProgramAppend, ProgramCut, ProgramMode:
		e.record.Status = machine.ExecExited
		if len(args) < 2 || g.files[id][args[0]] == nil || !g.files[id][args[0]].change(name, args[1:]) {
			e.record.ExitCode = 2
		}
	case ProgramCopy, ProgramWait:
		e.program = name
		if spec.TimeoutSeconds > 0 {
			e.timer = time.AfterFunc(time.Duration(spec.TimeoutSeconds)*time.Second, func() {
				g.mu.Lock()
				defer g.mu.Unlock()
				if e.record.Status == machine.ExecStarted {
					e.record.Status, e.record.TermSignal, e.record.TimedOut = machine.ExecExited, 9, true
				}
			})
		}
	default:
		return "no program " + strconv.Quote(name) + " in the guest"
	}
	return ""
}

// change does to the file's content what the program does with the words after
// the file's name, and reports whether it could.
func (f *guestFile) change(program string, words []string) bool {
	text := strings.Join(words, " ")
	switch program {
	case ProgramPut:
		f.content = append([]byte(text), f.content[min(len(text), len(f.content)):]...)
	case ProgramAppend:
		f.content = slices.Concat(f.content, []byte(text+"\n"))
	case ProgramCut:
		size, err := strconv.Atoi(text)
		if err != nil || size < 0 || size > len(f.content) {
			return false
		}
		f.content = f.content[:size:size]
	}
	return true
}

// endsProgram reports whether the signal ends a program: those whose default
// action ends a process and that the programs do not handle.
func endsProgram(signal int32) bool {
	switch signal {
	case 1, 2, 3, 9, 15:
		return true
	}
	return false
}

// endProgram ends a running program by the signal. g.mu is held.
func endProgram(e *guestExec, signal int32) {
	if e.timer != nil {
		e.timer.Stop()
	}
	e.record.Status, e.record.TermSignal = machine.ExecExited, signal
}

// takeInput gives a running program the bytes written to its input, and ends
// copy once the input is closed. g.mu is held.
func (g *Guest) takeInput(e *guestExec, fresh []byte) {
	if e.program != ProgramCopy {
		return
	}
	if len(fresh) > 0 {
		g.emit(e, machine.OutputStdout, string(fresh))
	}
	if e.closed {
		if e.timer != nil {
			e.timer.Stop()
		}
		e.record.Status = machine.ExecExited
	}
}

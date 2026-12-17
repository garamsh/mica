package memory

import (
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// The programs a Guest runs once RunsPrograms is called, by the first element
// of an exec's command. They are the commands the runtime API's conformance
// test names in its Config, so the daemon in process runs its exec scenarios.
const (
	// ProgramEcho prints its arguments joined by spaces and a newline on
	// stdout, then exits 0.
	ProgramEcho = "echo"
	// ProgramExit exits with its one argument as the code.
	ProgramExit = "exit"
	// ProgramCopy writes each byte of its input to stdout as it takes it, and
	// exits 0 once the input is closed.
	ProgramCopy = "copy"
	// ProgramWait runs until a signal ends it.
	ProgramWait = "wait"
)

// RunsPrograms makes every later Exec run its command as one of the programs
// above, and refuse to start any other command, with a record saying so,
// instead of starting it and leaving it to a test to end with Finish. A program
// that runs is ended by SIGHUP, SIGINT, SIGQUIT, SIGKILL or SIGTERM, recorded
// as that signal, and by the command's time limit, recorded as the guest ends
// a command at its limit.
func (g *Guest) RunsPrograms() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.programs = true
}

// startProgram starts the program the new exec's command names, or answers why
// it does not start. g.mu is held.
func (g *Guest) startProgram(e *guestExec, spec machine.ExecSpec) string {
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

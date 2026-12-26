package computerfake

import (
	"bytes"
	"strconv"
	"strings"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/internal/script"
)

const (
	sigKill = 9
	sigTerm = 15
	// signalled is what a shell adds to the number of the signal that ended a command.
	signalled = 128
)

// program is a command of the computer. It has no goroutine: what it does, it does when it is
// started, given input or signalled, with the computer locked.
type program struct {
	// write takes what the command prints, and done its end, once.
	write func(output computerv1alpha1.Output, data []byte)
	done  func(end *computerv1alpha1.ProcessEnd)
	tty   bool
	name  string
	ended bool
}

// start runs command, or ends p with the reason it does not start.
func (p *program) start(command []string, env map[string]string) {
	p.name = command[0]
	switch p.name {
	case "echo":
		p.print(strings.Join(command[1:], " ") + "\n")
		p.exit(0)
	case "printenv":
		if len(command) == 2 {
			p.print(env[command[1]] + "\n")
		}
		p.exit(0)
	case "cat", "sleep":
	case "seq":
		if len(command) == 3 {
			first, _ := strconv.Atoi(command[1])
			last, _ := strconv.Atoi(command[2])
			p.print(string(script.LinesAt(0, (last-first+1)*script.LineBytes)))
		}
		p.exit(0)
	case "sh":
		p.shell(command[len(command)-1])
	default:
		p.end(&computerv1alpha1.ProcessEnd{Code: 127, Reason: "no such command"})
	}
}

func (p *program) shell(text string) {
	p.name = text
	switch text {
	case script.Fail:
		p.exit(3)
	case script.Err:
		p.write(computerv1alpha1.Output_OUTPUT_STDERR, []byte("oops\n"))
		p.exit(0)
	case script.Stubborn, script.Group:
		p.print("ready\n")
	default:
		p.end(&computerv1alpha1.ProcessEnd{Code: 127, Reason: "no such script"})
	}
}

func (p *program) print(text string) {
	if p.tty {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	p.write(computerv1alpha1.Output_OUTPUT_STDOUT, []byte(text))
}

func (p *program) end(end *computerv1alpha1.ProcessEnd) {
	if !p.ended {
		p.ended = true
		p.done(end)
	}
}

func (p *program) exit(code int32) { p.end(&computerv1alpha1.ProcessEnd{Code: code}) }

// takesInput answers whether the command reads its input.
func (p *program) takesInput() bool { return !p.ended && (p.name == "cat" || p.tty) }

// input gives the command data; on a terminal the end-of-file character ends the input.
func (p *program) input(data []byte) {
	if !p.takesInput() {
		return
	}
	if !p.tty {
		p.write(computerv1alpha1.Output_OUTPUT_STDOUT, bytes.Clone(data))
		return
	}
	data, _, last := bytes.Cut(data, []byte{4})
	// The terminal echoes what is typed, and the command prints it.
	for range 2 {
		p.print(string(data))
	}
	if last {
		p.eof()
	}
}

func (p *program) eof() {
	if p.takesInput() {
		p.exit(0)
	}
}

func (p *program) signal(signal int32) {
	switch {
	case p.ended:
	case signal == sigTerm && p.name == script.Stubborn:
	case signal == sigTerm && p.name == script.Group:
		p.print("child ended\n")
		p.exit(0)
	case signal == 1, signal == 2, signal == 3, signal == sigKill, signal == sigTerm:
		p.end(&computerv1alpha1.ProcessEnd{Code: signalled + signal, Signal: signal})
	}
}

package nodeapi

import "fmt"

// TerminalContentType is the media type of a terminal's body both ways: one
// JSON object per line, the request's lines TerminalStart then TerminalInput,
// the answer's TerminalEvent. The call is full duplex: input is read while
// output is written.
const TerminalContentType = "application/x-ndjson"

// TerminalSize is a terminal's window size in character cells.
type TerminalSize struct {
	Rows    uint32 `json:"rows"`
	Columns uint32 `json:"columns"`
}

// maxTerminalCells is the largest row or column count a size may name.
const maxTerminalCells = 65535

// Validate refuses a size whose rows or columns are outside 1 to 65535.
func (s TerminalSize) Validate() error {
	if s.Rows < 1 || s.Rows > maxTerminalCells || s.Columns < 1 || s.Columns > maxTerminalCells {
		return fmt.Errorf("terminal size %dx%d is not 1 to %d rows and columns", s.Rows, s.Columns, maxTerminalCells)
	}
	return nil
}

// TerminalStart is a terminal's first request line: the command run on a new
// pseudo-terminal in the Sandbox's VM. No TERM is set unless Env gives one.
type TerminalStart struct {
	// Command is the program and its arguments; required.
	Command []string `json:"command"`
	// Env is added over the workload's environment by name.
	Env map[string]string `json:"env,omitempty"`
	// WorkingDir is absolute; empty is the workload's.
	WorkingDir string `json:"workingDir,omitempty"`
	// User is in the OCI image-config form; empty is the workload's.
	User string `json:"user,omitempty"`
	// Size is the terminal's first window size; required.
	Size TerminalSize `json:"size"`
}

// Validate refuses a start that an exec of the same command would refuse,
// or whose size is out of range.
func (s TerminalStart) Validate() error {
	if err := (ExecRequest{Command: s.Command, Env: s.Env, WorkingDir: s.WorkingDir, User: s.User}).Validate(); err != nil {
		return err
	}
	return s.Size.Validate()
}

// TerminalInput is a request line after the first: input for the terminal,
// a new window size, or the end of input. Closing the input leaves the
// terminal open; a client that wants the command to read end of file writes
// the terminal's end-of-file character.
type TerminalInput struct {
	// Data is written to the terminal; base64 in JSON.
	Data []byte `json:"data,omitempty"`
	// Resize sets the terminal's window size.
	Resize *TerminalSize `json:"resize,omitempty"`
	// Close ends the input once Data is written.
	Close bool `json:"close,omitempty"`
}

// TerminalEvent is an answer line: the terminal's output, or the end. The
// last line carries Exit; a client that ends the call before it ends the
// command with SIGHUP, as a closed terminal does.
type TerminalEvent struct {
	// Data is the terminal's output; base64 in JSON.
	Data []byte `json:"data,omitempty"`
	// Exit is set on the last line.
	Exit *ExecExit `json:"exit,omitempty"`
}

// Package baseapi is the JSON of the base calls of a computer, which are the node API's, version
// v1, as the fake computer and the conformance suite write it. This module imports no other API of
// MICA; the node API's own test runs the suite, so the two cannot come apart unseen.
package baseapi

// StreamContentType is the type of the lines exec and terminal answer.
const StreamContentType = "application/x-ndjson"

// Exec is the body of exec.
type Exec struct {
	Command        []string          `json:"command"`
	Env            map[string]string `json:"env,omitempty"`
	WorkingDir     string            `json:"workingDir,omitempty"`
	User           string            `json:"user,omitempty"`
	TimeoutSeconds uint32            `json:"timeoutSeconds,omitempty"`
}

// Event is one line of the answer of exec, or of terminal, which names no stream.
type Event struct {
	Stream string `json:"stream,omitempty"`
	Data   []byte `json:"data,omitempty"`
	Exit   *Exit  `json:"exit,omitempty"`
}

// Exit is how a command ended.
type Exit struct {
	Code   int32  `json:"code"`
	Signal int32  `json:"signal,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Size is a terminal's.
type Size struct {
	Rows    uint32 `json:"rows"`
	Columns uint32 `json:"columns"`
}

// Valid answers whether a terminal may have the size.
func (s Size) Valid() bool {
	return s.Rows > 0 && s.Rows < 1<<16 && s.Columns > 0 && s.Columns < 1<<16
}

// TerminalStart is the first line of the body of terminal.
type TerminalStart struct {
	Command    []string          `json:"command"`
	Env        map[string]string `json:"env,omitempty"`
	WorkingDir string            `json:"workingDir,omitempty"`
	User       string            `json:"user,omitempty"`
	Size       Size              `json:"size"`
}

// TerminalInput is each line after it.
type TerminalInput struct {
	Data   []byte `json:"data,omitempty"`
	Resize *Size  `json:"resize,omitempty"`
	Close  bool   `json:"close,omitempty"`
}

// Patch is the body of a file's PATCH.
type Patch struct {
	BaseDigest     string `json:"baseDigest"`
	ExpectedDigest string `json:"expectedDigest"`
	Patch          []byte `json:"patch"`
}

// Entry is one entry of files.
type Entry struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Size uint64 `json:"size"`
}

// Port is an exposed port.
type Port struct {
	Port int    `json:"port"`
	URL  string `json:"url,omitempty"`
}

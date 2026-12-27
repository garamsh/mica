// Package nodeapi is the node API's contract: the paths the node agent serves,
// what each call takes and answers, and the AuthZEN action each call is
// authorized as (ADR 0125 item 6). The node API is HTTP; its errors are the
// RFC 9457 problems of problem.go.
package nodeapi

import (
	"fmt"
	"regexp"
)

// Action is the name a call is authorized by, the AuthZEN action's name.
type Action string

// The actions of ADR 0125 item 6. Each call maps to exactly one; a call with
// no action is refused.
const (
	ActionWake       Action = "sandbox.wake"
	ActionPause      Action = "sandbox.pause"
	ActionRestart    Action = "sandbox.restart"
	ActionExec       Action = "sandbox.exec"
	ActionFileRead   Action = "sandbox.file.read"
	ActionFileWrite  Action = "sandbox.file.write"
	ActionTerminal   Action = "sandbox.terminal"
	ActionPortExpose Action = "sandbox.port.expose"
	ActionPortList   Action = "sandbox.port.list"
	ActionPortClose  Action = "sandbox.port.close"
	ActionPortProxy  Action = "sandbox.port.proxy"
	ActionPrepare    Action = "sandbox.prepare"
)

// QueryContainer is the optional query parameter of the exec, terminal, file
// and files calls that names the Pod's container the call runs in: a regular
// container or a sidecar. Empty is the Pod's main container.
const QueryContainer = "container"

// pathSandboxPrefix is the path every call on one Sandbox starts with.
const pathSandboxPrefix = "/v1/namespaces/{namespace}/sandboxes/{name}"

// Call is one call the node API serves.
type Call struct {
	// Method is the HTTP method; empty is every method.
	Method string
	// Pattern is the path, in net/http's pattern form.
	Pattern string
	// Action is what the call is authorized as.
	Action Action
}

// The calls this version serves. A file call names its guest path in the
// query parameter "path" (QueryPath); its action carries the path as the
// property "path" (PropertyPath). A port call but the listing names its guest
// port in the path, and its action carries it as the property "port"
// (PropertyPort).
var (
	CallWake       = Call{Method: "POST", Pattern: pathSandboxPrefix + "/wake", Action: ActionWake}
	CallPause      = Call{Method: "POST", Pattern: pathSandboxPrefix + "/pause", Action: ActionPause}
	CallExec       = Call{Method: "POST", Pattern: pathSandboxPrefix + "/exec", Action: ActionExec}
	CallFileRead   = Call{Method: "GET", Pattern: pathSandboxPrefix + "/file", Action: ActionFileRead}
	CallFileWrite  = Call{Method: "PUT", Pattern: pathSandboxPrefix + "/file", Action: ActionFileWrite}
	CallFilePatch  = Call{Method: "PATCH", Pattern: pathSandboxPrefix + "/file", Action: ActionFileWrite}
	CallFileRemove = Call{Method: "DELETE", Pattern: pathSandboxPrefix + "/file", Action: ActionFileWrite}
	CallFileList   = Call{Method: "GET", Pattern: pathSandboxPrefix + "/files", Action: ActionFileRead}
	CallFileSearch = Call{Method: "GET", Pattern: pathSandboxPrefix + "/files/search", Action: ActionFileRead}
	CallTerminal   = Call{Method: "POST", Pattern: pathSandboxPrefix + "/terminal", Action: ActionTerminal}
	CallPortExpose = Call{Method: "PUT", Pattern: pathSandboxPrefix + "/ports/{port}", Action: ActionPortExpose}
	CallPortList   = Call{Method: "GET", Pattern: pathSandboxPrefix + "/ports", Action: ActionPortList}
	CallPortClose  = Call{Method: "DELETE", Pattern: pathSandboxPrefix + "/ports/{port}", Action: ActionPortClose}
	// CallPortProxy passes a request of any method, a WebSocket's upgrade
	// included, to the guest port as the path after "proxy" (ADR 0166).
	CallPortProxy = Call{Pattern: pathSandboxPrefix + "/ports/{port}/proxy/{path...}", Action: ActionPortProxy}
	// CallPrepare has the Sandbox's node fetch an image before the Sandbox
	// changes to it (ADR 0238).
	CallPrepare = Call{Method: "POST", Pattern: pathSandboxPrefix + "/prepare", Action: ActionPrepare}
)

// Calls answers every call this version serves.
func Calls() []Call {
	return []Call{CallWake, CallPause, CallExec, CallFileRead, CallFileWrite, CallFilePatch, CallFileRemove, CallFileList, CallFileSearch, CallTerminal,
		CallPortExpose, CallPortList, CallPortClose, CallPortProxy, CallPrepare}
}

// Sandbox names the Sandbox a call acts on.
type Sandbox struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// dnsLabel is a Kubernetes namespace; dnsSubdomain a Sandbox's name.
var (
	dnsLabel     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	dnsSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

// Validate refuses a namespace that is not a DNS label or a name that is not
// a DNS subdomain, the forms Kubernetes gives them.
func (s Sandbox) Validate() error {
	if !dnsLabel.MatchString(s.Namespace) {
		return fmt.Errorf("namespace %q is not a DNS label", s.Namespace)
	}
	if !dnsSubdomain.MatchString(s.Name) {
		return fmt.Errorf("name %q is not a DNS subdomain", s.Name)
	}
	return nil
}

// State is a Sandbox's VM as wake and pause answer it.
type State string

// The states a VM is answered in.
const (
	StateRunning State = "Running"
	StatePaused  State = "Paused"
)

// StateResponse answers wake and pause: the VM's state after the call.
type StateResponse struct {
	State State `json:"state"`
}

// PrepareRequest is a prepare's body.
type PrepareRequest struct {
	// Image is the reference the Sandbox is to change to, as its Pod spec
	// will name it: pinned by a sha256 digest.
	Image string `json:"image"`
}

// PrepareState is how far a preparation is.
type PrepareState string

// The states a preparation is answered in.
const (
	// PreparePreparing is a fetch that goes on: the same call asks again.
	PreparePreparing PrepareState = "Preparing"
	// PrepareReady is an image the node holds.
	PrepareReady PrepareState = "Ready"
)

// PrepareResponse answers prepare. A fetch that failed is answered as a
// problem.
type PrepareResponse struct {
	Image string       `json:"image"`
	State PrepareState `json:"state"`
}

// ExecRequest is an exec's body: a command run in the Sandbox's VM, its
// output streamed back.
type ExecRequest struct {
	// Command is the program and its arguments; required.
	Command []string `json:"command"`
	// Env is added over the workload's environment by name.
	Env map[string]string `json:"env,omitempty"`
	// WorkingDir is absolute; empty is the workload's.
	WorkingDir string `json:"workingDir,omitempty"`
	// User is in the OCI image-config form; empty is the workload's.
	User string `json:"user,omitempty"`
	// TimeoutSeconds ends the command with SIGKILL after it; zero sets none.
	TimeoutSeconds uint32 `json:"timeoutSeconds,omitempty"`
}

// MaxTimeoutSeconds is the longest time limit an exec may ask for, a day.
const MaxTimeoutSeconds = 24 * 60 * 60

// Validate refuses an exec without a command, with an empty program, with an
// environment name that is empty or holds "=", with a relative working
// directory or with a time limit above MaxTimeoutSeconds.
func (r ExecRequest) Validate() error {
	if len(r.Command) == 0 || r.Command[0] == "" {
		return fmt.Errorf("command is required")
	}
	for name := range r.Env {
		if name == "" || containsByte(name, '=') {
			return fmt.Errorf("env name %q is empty or holds \"=\"", name)
		}
	}
	if r.WorkingDir != "" && r.WorkingDir[0] != '/' {
		return fmt.Errorf("workingDir %q is not absolute", r.WorkingDir)
	}
	if r.TimeoutSeconds > MaxTimeoutSeconds {
		return fmt.Errorf("timeoutSeconds %d is above %d", r.TimeoutSeconds, MaxTimeoutSeconds)
	}
	return nil
}

func containsByte(s string, b byte) bool {
	for i := range len(s) {
		if s[i] == b {
			return true
		}
	}
	return false
}

// ExecContentType is the media type of an exec's answer: one JSON ExecEvent
// per line, the last carrying Exit.
const ExecContentType = "application/x-ndjson"

// Stream names an output stream of an exec.
type Stream string

// The streams an exec's output comes on.
const (
	StreamStdout Stream = "stdout"
	StreamStderr Stream = "stderr"
)

// ExecEvent is one line of an exec's answer: output, or the end.
type ExecEvent struct {
	// Stream and Data are set on an output line; Data is base64 in JSON.
	Stream Stream `json:"stream,omitempty"`
	Data   []byte `json:"data,omitempty"`
	// Exit is set on the last line.
	Exit *ExecExit `json:"exit,omitempty"`
}

// ExecExit is how an exec ended.
type ExecExit struct {
	// Code is the exit code, or 128 plus the signal that ended the command.
	Code int32 `json:"code"`
	// Signal is the signal that ended the command, zero when it exited.
	Signal int32 `json:"signal,omitempty"`
	// Reason is set when the command did not run to its end, since it did not
	// start or the VM stopped under it, or when some of its output was lost.
	Reason string `json:"reason,omitempty"`
}

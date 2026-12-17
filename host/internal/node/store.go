// Package node is the node agent's core: the shim API server that keeps one
// VM per Pod on the node's mvmd (ADR 0126, ADR 0155) and the node API's calls
// on those VMs (ADR 0125). The records it keeps outlive the node agent's
// process, and the VMs outlive it too: mvmd holds them, not the node agent.
package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/garamsh/mvmd/lib/atomicfile"
)

// kind is what a held container is in its Pod.
type kind string

const (
	kindSandbox   kind = "sandbox"
	kindContainer kind = "container"
)

// procStatus is a held process's status, the shim API's values by name.
type procStatus string

const (
	statusCreated procStatus = "created"
	statusRunning procStatus = "running"
	statusStopped procStatus = "stopped"
)

// stdio is the host paths containerd made for a process's streams.
type stdio struct {
	Stdin    string `json:"stdin,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Terminal bool   `json:"terminal,omitempty"`
}

// exit is how a process ended.
type exit struct {
	Status   uint32    `json:"status"`
	ExitedAt time.Time `json:"exitedAt"`
}

// process is a held process: a container's own or an exec of it.
type process struct {
	PID    uint32     `json:"pid"`
	Status procStatus `json:"status"`
	Stdio  stdio      `json:"stdio"`
	Exit   *exit      `json:"exit,omitempty"`
	// Process is an exec's OCI process object, JSON; empty for a container's
	// own process.
	Process json.RawMessage `json:"process,omitempty"`
	// RuntimeExecID is the exec id the process runs under on mvmd, set once
	// it started.
	RuntimeExecID string `json:"runtimeExecId,omitempty"`
	// Relayed is how many output bytes were written to the stdio paths, so a
	// relay started again after a restart writes none twice.
	Relayed uint64 `json:"relayed,omitempty"`
	// InputWritten is how many input bytes were sent to mvmd.
	InputWritten uint64 `json:"inputWritten,omitempty"`
	// Signalled is the last signal Kill delivered to a container's VM, so a
	// VM seen stopped after it is answered as that signal ended it.
	Signalled uint32 `json:"signalled,omitempty"`
}

// pod is what a sandbox's spec says of its Pod, from the CRI annotations.
type pod struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	UID       string `json:"uid,omitempty"`
}

// container is a held container and its processes.
type container struct {
	ID         string              `json:"id"`
	Kind       kind                `json:"kind"`
	SandboxID  string              `json:"sandboxId"`
	Handler    string              `json:"handler"`
	Bundle     string              `json:"bundle"`
	CgroupPath string              `json:"cgroupPath,omitempty"`
	Pod        pod                 `json:"pod,omitzero"`
	MachineID  string              `json:"machineId,omitempty"`
	Proc       *process            `json:"process"`
	Execs      map[string]*process `json:"execs,omitempty"`
}

// records is everything the node agent keeps, as written to its state file.
type records struct {
	// Version is the file's format; a file of another is refused.
	Version    int                   `json:"version"`
	NextPID    uint32                `json:"nextPid"`
	Containers map[string]*container `json:"containers"`
}

const recordsVersion = 1

// firstPID is the first pid the node agent gives. A VM's process has no pid
// on the host, so the pid answered is the node agent's own number for it.
const firstPID = 1 << 22

// loadRecords reads the state file at path, or answers empty records when
// there is none.
func loadRecords(path string) (*records, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &records{Version: recordsVersion, NextPID: firstPID, Containers: map[string]*container{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read records: %w", err)
	}
	var r records
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("read records %s: %w", path, err)
	}
	if r.Version != recordsVersion {
		return nil, fmt.Errorf("read records %s: format version %d, not %d", path, r.Version, recordsVersion)
	}
	if r.Containers == nil {
		r.Containers = map[string]*container{}
	}
	return &r, nil
}

// save writes the records to path whole, replacing the file atomically.
func (r *records) save(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode records: %w", err)
	}
	if err := atomicfile.Write(path, raw, 0o600); err != nil {
		return fmt.Errorf("write records: %w", err)
	}
	return nil
}

func (r *records) newPID() uint32 {
	r.NextPID++
	return r.NextPID
}

// sandboxContainer answers the container of the Pod whose sandbox is
// sandboxID, the Pod's one VM.
func (r *records) sandboxContainer(sandboxID string) *container {
	for _, c := range r.Containers {
		if c.Kind == kindContainer && c.SandboxID == sandboxID {
			return c
		}
	}
	return nil
}

// byPod answers the container that runs the VM of the Pod namespace/name.
func (r *records) byPod(namespace, name string) *container {
	for _, c := range r.Containers {
		if c.Kind != kindSandbox || c.Pod.Namespace != namespace || c.Pod.Name != name {
			continue
		}
		return r.sandboxContainer(c.ID)
	}
	return nil
}

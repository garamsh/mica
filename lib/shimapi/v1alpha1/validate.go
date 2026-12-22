package v1alpha1

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
)

// idForm is containerd's identifier form: alphanumeric runs joined by one of
// ".", "_" or "-", at most maxIDLength long.
var idForm = regexp.MustCompile(`^[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*$`)

const maxIDLength = 76

// maxSignal is the highest signal number Linux defines.
const maxSignal = 64

func validateID(name, id string) error {
	if id == "" {
		return fmt.Errorf("%s is empty", name)
	}
	if len(id) > maxIDLength || !idForm.MatchString(id) {
		return fmt.Errorf("%s %q is not a containerd identifier", name, id)
	}
	return nil
}

// validateProcess refuses a missing or malformed container id, and an exec id
// that is set but malformed; an empty exec id names the container's process.
func validateProcess(containerID, execID string) error {
	if err := validateID("container_id", containerID); err != nil {
		return err
	}
	if execID == "" {
		return nil
	}
	return validateID("exec_id", execID)
}

// Validate refuses a create without a well-formed container and sandbox id,
// an absolute bundle, a kind, a runtime handler and a spec, or a sandbox that
// names a sandbox other than itself (shim-api.md).
func (r *CreateRequest) Validate() error {
	if err := validateID("container_id", r.GetContainerId()); err != nil {
		return err
	}
	if err := validateID("sandbox_id", r.GetSandboxId()); err != nil {
		return err
	}
	if !filepath.IsAbs(r.GetBundle()) {
		return fmt.Errorf("bundle %q is not absolute", r.GetBundle())
	}
	switch r.GetKind() {
	case ContainerKind_CONTAINER_KIND_SANDBOX:
		if r.GetSandboxId() != r.GetContainerId() {
			return fmt.Errorf("sandbox %q names sandbox %q, not itself", r.GetContainerId(), r.GetSandboxId())
		}
	case ContainerKind_CONTAINER_KIND_CONTAINER:
	default:
		return fmt.Errorf("kind %v is not a container kind", r.GetKind())
	}
	if r.GetRuntimeHandler() == "" {
		return errors.New("runtime_handler is empty")
	}
	if len(r.GetSpec()) == 0 {
		return errors.New("spec is empty")
	}
	return nil
}

// Validate refuses a start without a well-formed container id.
func (r *StartRequest) Validate() error {
	return validateProcess(r.GetContainerId(), r.GetExecId())
}

// Validate refuses an exec without a well-formed container and exec id or a
// process.
func (r *ExecRequest) Validate() error {
	if err := validateID("container_id", r.GetContainerId()); err != nil {
		return err
	}
	if err := validateID("exec_id", r.GetExecId()); err != nil {
		return err
	}
	if len(r.GetProcess()) == 0 {
		return errors.New("process is empty")
	}
	return nil
}

// Validate refuses a kill without a well-formed container id or with a signal
// Linux does not define.
func (r *KillRequest) Validate() error {
	if err := validateProcess(r.GetContainerId(), r.GetExecId()); err != nil {
		return err
	}
	if r.GetSignal() == 0 || r.GetSignal() > maxSignal {
		return fmt.Errorf("signal %d is not a Linux signal", r.GetSignal())
	}
	return nil
}

// Validate refuses a wait without a well-formed container id.
func (r *WaitRequest) Validate() error {
	return validateProcess(r.GetContainerId(), r.GetExecId())
}

// Validate refuses a state read without a well-formed container id.
func (r *StateRequest) Validate() error {
	return validateProcess(r.GetContainerId(), r.GetExecId())
}

// Validate refuses a delete without a well-formed container id.
func (r *DeleteRequest) Validate() error {
	return validateProcess(r.GetContainerId(), r.GetExecId())
}

package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// entrypointExec is the exec identifier the Guest Agent keeps for the
// entrypoint (guest.md); a client's Exec under it would run nothing.
const entrypointExec ExecID = "entrypoint"

// requireRunning refuses a guest access call unless the Machine exists and is
// Running.
func (s *service) requireRunning(id MachineID, call string) error {
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	m := *rec.Machine
	s.mu.Unlock()
	if err := m.requireAgent(call); err != nil {
		return err
	}
	if state := m.State; state != StateRunning {
		return fail(ErrPreconditionFailed, "Machine %q is %s; %s needs Running", id, state, call)
	}
	return nil
}

// requireRunningIn is requireRunning for a call that acts inside the guest: it
// also refuses a container the call names that the Machine has not, that is not
// running, or that an image-form Machine cannot have.
func (s *service) requireRunningIn(ctx context.Context, id MachineID, call string) error {
	if err := s.requireRunning(id, call); err != nil {
		return err
	}
	return s.containerRunning(ctx, id, call)
}

// requireOwnerAgent refuses an owner for a Machine whose guest reported no
// entrypoint user at its boot. An agent from before the owner existed reports
// none and drops the field, so the write would succeed without it.
func (s *service) requireOwnerAgent(id MachineID, owner *IDs) error {
	if owner == nil {
		return nil
	}
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	reported := rec.Machine.Entrypoint != nil
	s.mu.Unlock()
	if !reported {
		return fail(ErrPreconditionFailed, "Machine %q's guest agent reported no entrypoint user, so it may ignore an owner; stop and start the Machine to name one", id)
	}
	return nil
}

// requireFeature refuses a call that needs a feature of the Guest Agent on a
// Machine whose agent did not name it at the Machine's boot: an agent without
// it ignores what the feature adds (ADR 0118 item 12).
func (s *service) requireFeature(id MachineID, feature, call string) error {
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	agent := rec.Machine.Agent.clone()
	s.mu.Unlock()
	if !agent.Serves(feature) {
		version := "an agent that said nothing of itself"
		if agent != nil {
			version = fmt.Sprintf("agent version %q", agent.Version)
		}
		return fail(ErrPreconditionFailed, "Machine %q's guest has %s, which does not serve %q, so %s is refused", id, version, feature, call)
	}
	return nil
}

// agentServes reports whether the Machine's Guest Agent named the feature at
// the Machine's boot.
func (s *service) agentServes(id MachineID, feature string) bool {
	rec, err := s.machine(id)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return rec.Machine.Agent.Serves(feature)
}

// requireAgentOf refuses a call that needs the Guest Agent on an OS-form
// Machine, whatever its state.
func (s *service) requireAgentOf(id MachineID, call string) error {
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	m := *rec.Machine
	s.mu.Unlock()
	return m.requireAgent(call)
}

// requireGuestPath refuses a guest file path that is empty or not absolute, as
// the Guest Agent does, before the Guest is called.
func requireGuestPath(path string) error {
	switch {
	case path == "":
		return fail(ErrInvalid, "the path is empty")
	case !strings.HasPrefix(path, "/"):
		return fail(ErrInvalid, "the path %q is not absolute", path)
	}
	return nil
}

// requireFilePath refuses, besides what requireGuestPath refuses, a path a
// read, a write, a patch or a removal names no file at, as the Guest Agent does: one with a ".."
// component, or one with no component but the root, such as "/".
func requireFilePath(path string) error {
	if err := requireGuestPath(path); err != nil {
		return err
	}
	named := false
	for c := range strings.SplitSeq(path, "/") {
		switch c {
		case "..":
			return fail(ErrInvalid, "the path %q has a \"..\" component", path)
		case "", ".":
		default:
			named = true
		}
	}
	if !named {
		return fail(ErrInvalid, "the path %q names no file", path)
	}
	return nil
}

// guestFailure maps what a Guest returned to an outcome.
func guestFailure(err error, call string) *Error {
	switch {
	case errors.Is(err, ErrFileAbsent), errors.Is(err, ErrExecAbsent), errors.Is(err, ErrContainerAbsent):
		return fail(ErrNotFound, "%s: %v", call, err)
	case errors.Is(err, ErrNotRegular), errors.Is(err, ErrNotDirectory), errors.Is(err, ErrSignalInvalid), errors.Is(err, ErrInputInvalid), errors.Is(err, ErrPatternInvalid):
		return fail(ErrInvalid, "%s: %v", call, err)
	case errors.Is(err, ErrExecLimit):
		return fail(ErrExhausted, "%s: %v", call, err)
	case errors.Is(err, ErrPatchPrecondition), errors.Is(err, ErrExecNotRunning), errors.Is(err, ErrDirectoryNotEmpty):
		return fail(ErrPreconditionFailed, "%s: %v", call, err)
	default:
		return fail(ErrFailed, "%s: %v", call, err)
	}
}

func (s *service) Exec(ctx context.Context, id MachineID, exec ExecID, request RequestID, spec ExecSpec) (ExecRecord, error) {
	switch {
	case exec == "":
		return ExecRecord{}, fail(ErrInvalid, "the exec identifier is empty")
	case request == "":
		return ExecRecord{}, fail(ErrInvalid, "the request ID is empty")
	case len(spec.Command) == 0:
		return ExecRecord{}, fail(ErrInvalid, "the command is empty")
	}
	if exec == entrypointExec {
		return ExecRecord{}, fail(ErrInvalid, "the exec identifier %q belongs to the guest's entrypoint", exec)
	}
	if serviceExec(exec) {
		return ExecRecord{}, fail(ErrInvalid, "the exec identifier %q starts %q, which names a plugin's service", exec, serviceExecPrefix)
	}
	if spec.Terminal != nil {
		if err := spec.Terminal.check(); err != nil {
			return ExecRecord{}, err
		}
	}
	spec.Container = ContainerOf(ctx)
	defer s.lock(id)()
	return s.execs.start(ctx, id, exec, request, spec, func() (ExecSpec, error) {
		if err := s.requireRunningIn(ctx, id, "exec"); err != nil {
			return ExecSpec{}, err
		}
		if spec.Terminal != nil {
			if err := s.requireFeature(id, FeatureTerminal, "an exec on a terminal"); err != nil {
				return ExecSpec{}, err
			}
		}
		if spec.ProcessGroup {
			if err := s.requireFeature(id, FeatureProcessGroup, "an exec with a process group of its own"); err != nil {
				return ExecSpec{}, err
			}
		}
		asked := spec
		asked.HoldOutput = spec.HoldOutput && s.agentServes(id, FeatureHoldOutput)
		return asked, nil
	})
}

// carried reports whether the exec is one the ledger has no entry of on a
// Machine a restore made. Its command may run all the same, since the snapshot
// held the guest's memory, and with it its commands: the guest is asked.
func (s *service) carried(id MachineID, exec ExecID) (bool, error) {
	err := s.execs.known(id, exec)
	if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	rec, lookup := s.machine(id)
	if lookup != nil {
		return false, lookup
	}
	s.mu.Lock()
	restored := rec.Request.Snapshot != ""
	s.mu.Unlock()
	if !restored {
		return false, err
	}
	return true, nil
}

func (s *service) ReadExecOutput(ctx context.Context, id MachineID, exec ExecID, after, tail uint64, send func(OutputChunk) error) (ExecRecord, error) {
	if exec == entrypointExec && ContainerOf(ctx) != "" {
		return s.readContainerEntrypoint(ctx, id, after, tail, send)
	}
	if exec == entrypointExec {
		if err := s.requireAgentOf(id, "read exec output"); err != nil {
			return ExecRecord{}, err
		}
		return s.readEntrypoint(ctx, id, after, tail, send)
	}
	carried, err := s.carried(id, exec)
	if serviceExec(exec) || carried {
		// A plugin's service is the guest's (ADR 0180 item 4), and so is a
		// command that came with a snapshot (ADR 0253): micad keeps no entry of
		// it, and its output and record are the guest's while the Machine runs.
		if err := s.requireRunningIn(ctx, id, "read exec output"); err != nil {
			return ExecRecord{}, err
		}
		record, _, err := s.execs.readGuest(ctx, id, exec, OutputRead{After: after, Tail: tail}, send)
		return record, err
	}
	if err != nil {
		return ExecRecord{}, err
	}
	return s.execs.read(ctx, id, exec, after, tail, send, func() error { return s.requireRunningIn(ctx, id, "read exec output") })
}

func (s *service) SignalExec(ctx context.Context, id MachineID, exec ExecID, signal int32) error {
	switch {
	case exec == "":
		return fail(ErrInvalid, "the exec identifier is empty")
	case signal < 1:
		return fail(ErrInvalid, "%d is not a signal number", signal)
	}
	if err := s.requireRunningIn(ctx, id, "signal exec"); err != nil {
		return err
	}
	if exec == entrypointExec {
		// The guest holds the entrypoint in its exec table and signals it as any
		// command (guest.md); micad keeps no record of it.
		if err := s.guest.Signal(ctx, id, exec, signal); err != nil {
			return guestFailure(err, "signal exec")
		}
		return nil
	}
	if !serviceExec(exec) {
		if _, err := s.carried(id, exec); err != nil {
			return err
		}
	}
	if err := s.guest.Signal(ctx, id, exec, signal); err != nil {
		return guestFailure(err, "signal exec")
	}
	return nil
}

// maxExecInput is the most one WriteExecInput carries, which keeps one call
// to one message of the channel.
const maxExecInput = 1 << 20

func (s *service) WriteExecInput(ctx context.Context, id MachineID, exec ExecID, offset uint64, data []byte, closeInput bool) (ExecInput, error) {
	switch {
	case exec == "":
		return ExecInput{}, fail(ErrInvalid, "the exec identifier is empty")
	case exec == entrypointExec:
		return ExecInput{}, fail(ErrInvalid, "the guest's entrypoint takes no input")
	case len(data) > maxExecInput:
		return ExecInput{}, fail(ErrInvalid, "the input is %d bytes; at most %d to a call", len(data), maxExecInput)
	}
	if err := s.requireRunningIn(ctx, id, "write exec input"); err != nil {
		return ExecInput{}, err
	}
	if _, err := s.carried(id, exec); err != nil {
		return ExecInput{}, err
	}
	taken, err := s.guest.WriteExecInput(ctx, id, exec, offset, data, closeInput)
	if err != nil {
		return ExecInput{}, guestFailure(err, "write exec input")
	}
	return taken, nil
}

func (s *service) ResizeTerminal(ctx context.Context, id MachineID, exec ExecID, size TerminalSize) error {
	switch {
	case exec == "":
		return fail(ErrInvalid, "the exec identifier is empty")
	case exec == entrypointExec:
		return fail(ErrInvalid, "the guest's entrypoint runs on no terminal")
	}
	if err := size.check(); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "resize terminal"); err != nil {
		return err
	}
	if err := s.requireFeature(id, FeatureTerminal, "a terminal resize"); err != nil {
		return err
	}
	carried, err := s.carried(id, exec)
	if err != nil {
		return err
	}
	if !carried {
		held, err := s.execs.entryOf(id, exec)
		if err != nil {
			return err
		}
		if held.Spec.Terminal == nil {
			return fail(ErrPreconditionFailed, "exec %q was started with no terminal", exec)
		}
	}
	if err := s.guest.ResizeTerminal(ctx, id, exec, size); err != nil {
		return guestFailure(err, "resize terminal")
	}
	return nil
}

func (s *service) ReadFile(ctx context.Context, id MachineID, path string, send func(chunk []byte) error) error {
	if err := requireFilePath(path); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "read file"); err != nil {
		return err
	}
	err := s.guest.ReadFile(ctx, id, path, send)
	switch {
	case errors.Is(err, ErrFileChanged):
		return fmt.Errorf("read file: %w", err)
	case err != nil:
		return guestFailure(err, "read file")
	}
	return nil
}

func (s *service) WriteFile(ctx context.Context, id MachineID, path string, owner *IDs, content io.Reader) error {
	if err := requireFilePath(path); err != nil {
		return err
	}
	if err := checkOwner(owner); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "write file"); err != nil {
		return err
	}
	if err := s.requireOwnerAgent(id, owner); err != nil {
		return err
	}
	if err := s.guest.WriteFile(ctx, id, path, owner, content); err != nil {
		return guestFailure(err, "write file")
	}
	return nil
}

func (s *service) PatchFile(ctx context.Context, id MachineID, path, baseDigest, expectedDigest string, owner *IDs, patch []byte) error {
	if err := requireFilePath(path); err != nil {
		return err
	}
	if err := checkOwner(owner); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "patch file"); err != nil {
		return err
	}
	if err := s.requireOwnerAgent(id, owner); err != nil {
		return err
	}
	if _, err := s.guest.PatchFile(ctx, id, path, baseDigest, expectedDigest, owner, patch); err != nil {
		return guestFailure(err, "patch file")
	}
	return nil
}

// RemoveFile names a target state, so a path the guest finds nothing at is
// the success a repeat answers.
func (s *service) RemoveFile(ctx context.Context, id MachineID, path string) error {
	if err := requireFilePath(path); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "remove file"); err != nil {
		return err
	}
	if err := s.requireFeature(id, FeatureRemoveFile, "remove file"); err != nil {
		return err
	}
	if err := s.guest.RemoveFile(ctx, id, path); err != nil && !errors.Is(err, ErrFileAbsent) {
		return guestFailure(err, "remove file")
	}
	return nil
}

func (s *service) ListFiles(ctx context.Context, id MachineID, path string, send func(entries []FileEntry) error) error {
	if err := requireGuestPath(path); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "list files"); err != nil {
		return err
	}
	if err := s.guest.ListFiles(ctx, id, path, send); err != nil {
		return guestFailure(err, "list files")
	}
	return nil
}

func (s *service) SearchFiles(ctx context.Context, id MachineID, path, pattern string, send func(paths []string) error) error {
	if err := requireGuestPath(path); err != nil {
		return err
	}
	if err := s.requireRunningIn(ctx, id, "search files"); err != nil {
		return err
	}
	if err := s.guest.SearchFiles(ctx, id, path, pattern, send); err != nil {
		return guestFailure(err, "search files")
	}
	return nil
}

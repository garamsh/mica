package memory

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// entrypointExec is the exec ID of a container's process, as the Guest Agent
// names it (guest.md §Containers).
const entrypointExec machine.ExecID = "entrypoint"

// guestContainer is a container a Pod-form guest holds.
type guestContainer struct {
	spec  machine.GuestContainer
	state machine.ContainerState
}

// scope is the key the files and probes of the guest's own root, or of a
// container's root, are held by: a container's root is its own, and shares
// neither files nor environment with another or with the guest's.
func scope(ctx context.Context, id machine.MachineID) machine.MachineID {
	if name := machine.ContainerOf(ctx); name != "" {
		return id + "\x00" + machine.MachineID(name)
	}
	return id
}

// execKey is the key an exec is held by: an exec of a container is its own,
// whatever its ID, as every container has an "entrypoint".
func execKey(ctx context.Context, id machine.MachineID, exec machine.ExecID) machine.ExecID {
	if name := machine.ContainerOf(ctx); name != "" {
		return machine.ExecID(string(id) + "\x00" + name + "\x00" + string(exec))
	}
	return exec
}

// status is the container as the guest answers of it. g.mu is held.
func (g *Guest) status(id machine.MachineID, name string, c *guestContainer) machine.GuestContainerStatus {
	status := machine.GuestContainerStatus{State: c.state}
	if e := g.execs[execKey(machine.WithContainer(context.Background(), name), id, entrypointExec)]; e != nil {
		record := e.record
		status.Process = &record
		if record.Status != machine.ExecStarted {
			status.State = machine.ContainerExited
		}
	}
	return status
}

// CreateContainer implements machine.Guest. Its step is "create-container". A
// repeat of a container the guest holds answers as it stands.
func (g *Guest) CreateContainer(ctx context.Context, id machine.MachineID, c machine.GuestContainer) (machine.GuestContainerStatus, error) {
	if err := g.enter("create-container"); err != nil {
		return machine.GuestContainerStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return machine.GuestContainerStatus{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.Contains(g.agent.Features, machine.FeatureContainers) {
		return machine.GuestContainerStatus{}, machine.ErrPodUnsupported
	}
	if held := g.containers[id][c.Name]; held != nil {
		return g.status(id, c.Name, held), nil
	}
	if g.containers[id] == nil {
		g.containers[id] = make(map[string]*guestContainer)
	}
	held := &guestContainer{spec: c, state: machine.ContainerCreated}
	g.containers[id][c.Name] = held
	g.created[id] = append(g.created[id], c)
	return g.status(id, c.Name, held), nil
}

// Created returns the containers the guest of the Machine was told to create,
// in order, each as it was sent.
func (g *Guest) Created(id machine.MachineID) []machine.GuestContainer {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.created[id])
}

// holds is the container the guest holds, or a record of a container the
// guest holds no record of, as a restored Machine's guest does: the daemon
// names it, so it is one the snapshot held, and it runs.
func (g *Guest) holds(id machine.MachineID, name string) *guestContainer {
	if c := g.containers[id][name]; c != nil {
		return c
	}
	if g.containers[id] == nil {
		g.containers[id] = make(map[string]*guestContainer)
	}
	c := &guestContainer{spec: machine.GuestContainer{ContainerSpec: machine.ContainerSpec{Name: name}}, state: machine.ContainerRunning}
	g.containers[id][name] = c
	e := &guestExec{record: machine.ExecRecord{ID: entrypointExec, Status: machine.ExecStarted}, program: ProgramWait}
	g.execs[execKey(machine.WithContainer(context.Background(), name), id, entrypointExec)] = e
	return c
}

// StartContainer implements machine.Guest. Its step is "start-container". The
// process runs as Exec runs a command, from the container's command, or the
// program that waits when it has none, and copy when it has an input or a
// terminal.
func (g *Guest) StartContainer(ctx context.Context, id machine.MachineID, name string) (machine.GuestContainerStatus, error) {
	if err := g.enter("start-container"); err != nil {
		return machine.GuestContainerStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return machine.GuestContainerStatus{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.holds(id, name)
	if c.state != machine.ContainerCreated {
		return g.status(id, name, c), nil
	}
	c.state = machine.ContainerRunning
	cctx := machine.WithContainer(context.Background(), name)
	e := &guestExec{record: machine.ExecRecord{ID: entrypointExec, Status: machine.ExecStarted}, stdin: c.spec.Stdin}
	if c.spec.Terminal != nil {
		e.sizes = []machine.TerminalSize{*c.spec.Terminal}
	}
	if g.programs {
		spec := machine.ExecSpec{Command: slices.Clone(c.spec.Run.Command), Stdin: c.spec.Stdin, Terminal: c.spec.Terminal}
		if len(spec.Command) == 0 {
			spec.Command = []string{ProgramWait}
			if spec.Stdin || spec.Terminal != nil {
				spec.Command = []string{ProgramCopy}
			}
		}
		run, err := g.runOf(cctx, id, spec)
		if err != nil {
			return machine.GuestContainerStatus{}, err
		}
		if reason := g.startProgram(e, spec, run); reason != "" {
			e.record = machine.ExecRecord{ID: entrypointExec, Status: machine.ExecNotStarted, Reason: reason}
		}
	}
	g.execs[execKey(cctx, id, entrypointExec)] = e
	return g.status(id, name, c), nil
}

// StopContainer implements machine.Guest. Its step is "stop-container". The
// process takes the signal, SIGTERM for 0, and a program ends by it as Signal
// ends one; the grace is not waited for.
func (g *Guest) StopContainer(ctx context.Context, id machine.MachineID, name string, signal int32, _ time.Duration) (machine.GuestContainerStatus, error) {
	if err := g.enter("stop-container"); err != nil {
		return machine.GuestContainerStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return machine.GuestContainerStatus{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.holds(id, name)
	if signal == 0 {
		signal = 15
	}
	if e := g.execs[execKey(machine.WithContainer(context.Background(), name), id, entrypointExec)]; e != nil && e.record.Status == machine.ExecStarted {
		if e.timer != nil {
			e.timer.Stop()
		}
		e.record.Status, e.record.TermSignal = machine.ExecExited, signal
	}
	if c.state == machine.ContainerCreated {
		c.state = machine.ContainerExited
	}
	return g.status(id, name, c), nil
}

// DeleteContainer implements machine.Guest. Its step is "delete-container". A
// container the guest does not hold is machine.ErrContainerAbsent.
func (g *Guest) DeleteContainer(ctx context.Context, id machine.MachineID, name string) error {
	if err := g.enter("delete-container"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cctx := machine.WithContainer(context.Background(), name)
	// The layer is removed with a container the guest has forgotten, too.
	defer delete(g.files, scope(cctx, id))
	if g.containers[id][name] == nil {
		return machine.ErrContainerAbsent
	}
	delete(g.containers[id], name)
	delete(g.execs, execKey(cctx, id, entrypointExec))
	return nil
}

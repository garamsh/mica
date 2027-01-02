package node

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// PodVM is the VM of a Pod to make where no containerd asks for it. ID names
// the sandbox, and the Machine too.
type PodVM struct {
	ID, Handler          string
	Namespace, Name, UID string
}

// CreateVM makes the VM of a Pod, which the PodReader is asked for, as Create
// does for containerd, and Start starts it. The containers of the Pod are made
// by CreateContainer once it runs, and Kill, Wait and Delete are theirs and
// its own as they are containerd's.
func (s *Shim) CreateVM(ctx context.Context, vm PodVM) error {
	runtime, ok := s.runtimes[vm.Handler]
	if !ok {
		return status.Errorf(codes.FailedPrecondition, "this host has no micad %q", vm.Handler)
	}
	if s.pods == nil {
		return status.Error(codes.FailedPrecondition, "no Pods are read")
	}
	p := pod{Namespace: vm.Namespace, Name: vm.Name, UID: vm.UID}
	read, err := s.pods.Pod(ctx, vm.Namespace, vm.Name)
	if err != nil {
		return planError(fmt.Errorf("%w: %s/%s: %v", errSizeNotRead, vm.Namespace, vm.Name, err))
	}
	c := &container{ID: vm.ID, Kind: kindSandbox, SandboxID: vm.ID, MachineID: vm.ID, Handler: vm.Handler, Pod: p, Proc: &process{Status: statusCreated}}
	_, err = s.createSandbox(ctx, runtime, c, read.Annotations, func() (*podPlan, error) { return s.planOf(ctx, p, nil) })
	return err
}

// CreateContainer makes the container id of the running VM sandboxID, which
// Start starts.
func (s *Shim) CreateContainer(ctx context.Context, sandboxID, id string, run ContainerRun) error {
	s.mu.Lock()
	sandbox, _, err := s.find(sandboxID, "")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	c := &container{ID: id, Kind: kindContainer, SandboxID: sandboxID, Handler: sandbox.Handler, Proc: &process{Status: statusCreated}}
	_, err = s.createContainer(ctx, s.runtimes[sandbox.Handler], c, run)
	return err
}

// DeleteVM deletes the VM of a Pod, whose containers are deleted, and the disk
// it had. One that was made and never recorded, because the host ended in
// between, goes too, and one that is gone is left so.
func (s *Shim) DeleteVM(ctx context.Context, vm PodVM) error {
	s.mu.Lock()
	_, held := s.recs.Containers[vm.ID]
	s.mu.Unlock()
	if held {
		_, err := s.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: vm.ID})
		return err
	}
	runtime, ok := s.runtimes[vm.Handler]
	if !ok {
		return status.Errorf(codes.FailedPrecondition, "this host has no micad %q", vm.Handler)
	}
	_, err := runtime.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: vm.ID})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return runtimeError("delete machine "+vm.ID, err)
	}
	return nil
}

// Phase is where a VM or a container of a Pod stands.
type Phase string

const (
	PhaseCreated Phase = "created"
	PhaseRunning Phase = "running"
	PhaseEnded   Phase = "ended"
)

// Standing is what the records say of a VM or a container. Status and EndedAt
// are its end's, and WithVM says the container ended because its VM did.
type Standing struct {
	Phase   Phase
	Status  uint32
	EndedAt time.Time
	WithVM  bool
	// Asleep is ReasonPaused or ReasonNodeSnapshot while a VM sleeps there,
	// and Held says that it sleeps until ResumeVM.
	Asleep string
	Held   bool
	// Name is a container's in its Pod.
	Name string
}

// Standing answers how the VM or the container id stands, and false for one
// that is not held.
func (s *Shim) Standing(id string) (Standing, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[id]
	if !ok {
		return Standing{}, false
	}
	at := c.standing()
	if c.Kind == kindSandbox && at.Phase == PhaseRunning {
		at.Held = c.Held
		if c.Disk != nil {
			at.Asleep = ReasonNodeSnapshot
		} else if _, paused, _ := s.sleep.asleep(id); paused {
			at.Asleep = ReasonPaused
		}
	}
	return at, true
}

// SuspendVM puts the running VM id to sleep on the host's disk and holds it
// there: no call wakes it until ResumeVM. One that cannot be moved to the disk
// is held asleep in memory, and the error says why.
func (s *Shim) SuspendVM(ctx context.Context, id string) error {
	target, err := s.setHeld(id, true)
	if err != nil {
		return err
	}
	const cause = "its Sandbox is suspended"
	if _, err := pauseVM(ctx, target, cause); err != nil {
		return err
	}
	if _, err := s.sleepToDisk(ctx, id, cause); err != nil {
		if at, _ := s.Standing(id); at.Asleep == ReasonNodeSnapshot {
			// It was on the disk already, or what is left to do there is
			// the DiskSleeper's.
			return nil
		}
		return fmt.Errorf("it stays paused in memory: %w", err)
	}
	return nil
}

// ResumeVM wakes the VM id that SuspendVM held asleep. One that does not wake
// is held on.
func (s *Shim) ResumeVM(ctx context.Context, id string) error {
	target, err := s.setHeld(id, false)
	if err != nil {
		return err
	}
	if _, err := wakeVM(ctx, target); err != nil {
		_, heldErr := s.setHeld(id, true)
		return errors.Join(err, heldErr)
	}
	return nil
}

// setHeld records whether the running VM id is held asleep, once no wake of it
// goes on.
func (s *Shim) setHeld(id string, held bool) (*vm, error) {
	defer s.sleep.turning(id)()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[id]
	if !ok || c.Kind != kindSandbox {
		return nil, notFound(id, "")
	}
	if c.Proc.Status != statusRunning {
		return nil, status.Errorf(codes.FailedPrecondition, "the VM %q is %s", id, c.Proc.Status)
	}
	if c.Held != held {
		c.Held = held
		if err := s.save(); err != nil {
			c.Held = !held
			return nil, err
		}
	}
	return s.vmLocked(c), nil
}

// holds answers whether the VM of key is held asleep.
func (s *Shim) holds(key string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[key]
	return ok && c.Held
}

// HoldsMachine answers whether the Machine id is one of a VM it holds. A VM
// gets another one at each wake from the disk.
func (s *Shim) HoldsMachine(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.recs.Containers {
		if c.Kind == kindSandbox && (c.MachineID == id || c.Disk != nil && c.Disk.Restoring == id) {
			return true
		}
	}
	return false
}

// StandingOf answers how each container of the VM sandboxID stands, by id.
func (s *Shim) StandingOf(sandboxID string) map[string]Standing {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := map[string]Standing{}
	for _, c := range s.recs.containersOf(sandboxID) {
		held[c.ID] = c.standing()
	}
	return held
}

func (c *container) standing() Standing {
	at := Standing{Phase: PhaseCreated, Name: c.KubernetesName}
	switch {
	case c.Proc.Status == statusRunning:
		at.Phase = PhaseRunning
	case c.Proc.Status == statusStopped:
		at.Phase = PhaseEnded
		if end := c.Proc.Exit; end != nil {
			at.Status, at.EndedAt, at.WithVM = end.Status, end.ExitedAt, end.WithVM
		}
	}
	return at
}

// StartAgain runs again what ended with no call asking for it: a VM, which
// starts on the disk it had, or a container that ended because its VM did,
// which starts on what it wrote (RA-196). It is refused for anything else. A
// call that was cut off is repeated: what it had started is then found
// running. A container that its Machine does not start again ended for good,
// and its Standing says so from then on.
func (s *Shim) StartAgain(ctx context.Context, id string) error {
	key, isContainer := s.vmKey(id)
	if isContainer {
		defer s.sleep.use(key)()
		if err := s.wakeFor(ctx, key); err != nil {
			return err
		}
	} else {
		// The devices are opened again once the plugins are merged again.
		s.computers.sleep(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, err := s.find(id, "")
	if err != nil {
		return err
	}
	k := procKey{id, ""}
	if what := s.busy[k]; what != "" {
		return status.Errorf(codes.FailedPrecondition, "process is %s", what)
	}
	if p.Status != statusStopped || p.Exit == nil || p.Signalled != 0 || c.Kind == kindContainer && !p.Exit.WithVM {
		return status.Errorf(codes.FailedPrecondition, "%q is not one that ended with no call asking for it", id)
	}
	sandbox := s.recs.Containers[c.SandboxID]
	if c.Kind == kindContainer && (sandbox == nil || sandbox.Proc.Status != statusRunning) {
		return status.Errorf(codes.FailedPrecondition, "the VM of sandbox %q is not running", c.SandboxID)
	}
	runtime, machineID, name := s.runtimes[c.Handler], sandbox.MachineID, c.Name
	s.busy[k] = "starting"
	s.mu.Unlock()
	if c.Kind == kindSandbox {
		err = startMachineAgain(ctx, runtime, machineID)
	} else {
		err = startContainerAgain(ctx, runtime, machineID, name)
	}
	s.mu.Lock()
	delete(s.busy, k)
	if errors.Is(err, errEndedForGood) {
		p.Exit.WithVM = false
		return s.save()
	}
	if err != nil {
		return err
	}
	// What was read of the Machine before this start is of the run that ended.
	s.restarts[machineID] += 2
	p.Status, p.Exit, p.Relayed = statusRunning, nil, 0
	if c.Kind == kindSandbox {
		c.Held = false
		c.boots++
	}
	s.done[k] = make(chan struct{})
	if c.Kind == kindSandbox {
		s.watch(id)
	} else {
		s.relayEntrypoint(id)
	}
	return s.save()
}

// StopVM stops the running VM id of a Pod and keeps its disk. Its end is
// recorded as one that no Kill asked for, so StartAgain runs the VM and what
// ran in it again on what they wrote.
func (s *Shim) StopVM(ctx context.Context, id string) error {
	s.mu.Lock()
	c, _, err := s.find(id, "")
	if err != nil {
		s.mu.Unlock()
		return err
	}
	runtime, machineID := s.runtimes[c.Handler], c.MachineID
	s.mu.Unlock()
	if _, err := runtime.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machineID, GracePeriod: durationpb.New(StopGrace)}); err != nil {
		return runtimeError("stop machine "+machineID, err)
	}
	return nil
}

// startMachineAgain starts a Machine that ended. One that is faulted is
// stopped first, which is the one call that leads it out of that state.
func startMachineAgain(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID string) error {
	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	if err != nil {
		return runtimeError("inspect machine "+machineID, err)
	}
	if resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED {
		if _, err := runtime.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machineID, GracePeriod: durationpb.New(0)}); err != nil {
			return runtimeError("stop machine "+machineID, err)
		}
	}
	if _, err := runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: machineID}); err != nil {
		return runtimeError("start machine "+machineID, err)
	}
	return nil
}

// errEndedForGood is a container cut short in a VM that runs on, which micad
// starts no more.
var errEndedForGood = errors.New("the container was cut short and its VM was not")

// startContainerAgain starts a container that its VM's end cut short. One that
// ran again and has ended of itself meanwhile is refused by micad and counts as
// started: the watch then finds the end it had. One that micad refuses and that
// still has the end it had is errEndedForGood.
func startContainerAgain(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID, name string) error {
	_, refused := runtime.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: machineID, Name: name})
	if refused == nil {
		return nil
	}
	if v1alpha2.KindOf(refused) != v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
		return runtimeError("start container "+name+" in machine "+machineID, refused)
	}
	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	if err != nil {
		return runtimeError("inspect machine "+machineID, err)
	}
	m := resp.GetMachine()
	if m.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return runtimeError("start container "+name+" in machine "+machineID, refused)
	}
	for _, held := range m.GetContainers() {
		if held.GetName() == name && endedWithVM(held.GetExit()) {
			return errEndedForGood
		}
	}
	return nil
}

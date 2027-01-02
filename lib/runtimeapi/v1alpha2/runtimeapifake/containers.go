package runtimeapifake

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// featureContainers is the Guest Agent feature the container calls need; the fake's Pod-form
// Machines report it.
const featureContainers = "containers/v1"

// featureClaims is what an agent that mounts claim volumes announces.
const featureClaims = "claims/v1"

// podContainer is a container of a Pod-form Machine: its own root of the guest, and the request
// that made it, which a repeat is compared with.
type podContainer struct {
	guestScope
	pb      *v1alpha2.Container
	created *v1alpha2.CreateContainerRequest
	// forgotten is set when the Machine's VM ended under the container: the guest that boots next
	// holds no such container, and its writable layer, which is guestScope's files, is kept.
	forgotten bool
}

// scopes are the roots of the guest: its own and each container's.
func (m *machine) scopes() []*guestScope {
	out := []*guestScope{&m.guestScope}
	for _, c := range m.containers {
		out = append(out, &c.guestScope)
	}
	return out
}

// checkContainerField refuses a container name on a Machine that has no containers.
func (m *machine) checkContainerField(container string) error {
	if container != "" && m.pb.GetPod() == nil {
		return invalid("Machine " + m.pb.GetId() + " is not of the Pod form and takes no container, which the call names as " + container)
	}
	return nil
}

// scope is the root a call names: the guest's own for an empty container, else the container's,
// which must exist.
func (m *machine) scope(container string) (*guestScope, error) {
	if container == "" {
		return &m.guestScope, nil
	}
	if err := m.checkContainerField(container); err != nil {
		return nil, err
	}
	c, ok := m.containers[container]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "Machine "+m.pb.GetId()+" has no container "+container)
	}
	return &c.guestScope, nil
}

// settleContainers records the end of each running container whose process has ended since it
// was last looked at.
func (m *machine) settleContainers(now time.Time) {
	for _, c := range m.containers {
		if c.pb.GetState() != v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
			continue
		}
		if e := c.execs[entrypointExec]; e != nil && !e.running() {
			c.pb.State = v1alpha2.ContainerState_CONTAINER_STATE_EXITED
			c.pb.Exit = proto.CloneOf(e.record)
			c.pb.EndedAt = timestamppb.New(now)
		}
	}
}

// exitUnderneath is the exit code of a container whose VM ended under it.
const exitUnderneath = 255

// endContainers ends every running container as a VM that ended under them does.
func (m *machine) endContainers(now time.Time) {
	for _, c := range m.containers {
		if c.pb.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
			c.pb.State = v1alpha2.ContainerState_CONTAINER_STATE_EXITED
			c.pb.Exit = &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: exitUnderneath, Reason: "the Machine ended under the container", EndedAt: timestamppb.New(now)}
			c.pb.EndedAt = timestamppb.New(now)
			c.forgotten = true
		}
	}
}

// podMachine returns the Pod-form Machine a container call names. s.mu is held.
func (s *Server) podMachine(id string) (*machine, error) {
	m, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	if m.pb.GetOsBoot() != nil {
		return nil, osFormRefusal(m)
	}
	if m.pb.GetPod() == nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" is not of the Pod form")
	}
	return m, nil
}

// needRunning refuses a call that needs the Machine's guest while it is not Running.
func needRunning(m *machine) error {
	if m.pb.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+m.pb.GetState().String()+", not Running")
	}
	return nil
}

func (m *machine) container(name string) (*podContainer, error) {
	c, ok := m.containers[name]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "Machine "+m.pb.GetId()+" has no container "+name)
	}
	return c, nil
}

// newPodContainer is the container a request makes, Created, with its report.
func newPodContainer(req *v1alpha2.CreateContainerRequest) *podContainer {
	return &podContainer{
		guestScope: newScope(req.GetUser(), envOf(req.GetEnv()), req.GetWorkingDir(), req.GetImageDigest()),
		pb: &v1alpha2.Container{
			Name: req.GetName(), KubernetesName: req.GetKubernetesName(), ImageDigest: req.GetImageDigest(),
			State: v1alpha2.ContainerState_CONTAINER_STATE_CREATED,
		},
		created: proto.CloneOf(req),
	}
}

// CreateContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) CreateContainer(_ context.Context, req *v1alpha2.CreateContainerRequest) (*v1alpha2.CreateContainerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	if err := validateContainer(req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.podMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if c, ok := m.containers[req.GetName()]; ok {
		if c.created.GetRequestId() != req.GetRequestId() || !proto.Equal(c.created, req) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "container "+req.GetName()+" exists with another request ID or other parameters")
		}
		return &v1alpha2.CreateContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
	}
	if err := needRunning(m); err != nil {
		return nil, err
	}
	volumes := map[string]bool{}
	for _, v := range m.pb.GetPod().GetVolumes() {
		volumes[v.GetName()] = true
	}
	for _, mount := range req.GetMounts() {
		if !volumes[mount.GetVolume()] {
			return nil, invalid("mounts: the Machine has no volume " + mount.GetVolume())
		}
	}
	if _, ok := s.images[req.GetImageDigest()]; !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "image "+req.GetImageDigest()+" is not on the node")
	}
	c := newPodContainer(req)
	m.containers[req.GetName()] = c
	m.pb.Containers = append(m.pb.Containers, c.pb)
	slices.SortFunc(m.pb.Containers, func(a, b *v1alpha2.Container) int { return cmp.Compare(a.GetName(), b.GetName()) })
	for _, p := range req.GetProbes() {
		m.pb.Probes = append(m.pb.Probes, &v1alpha2.ProbeResult{Container: req.GetName(), Name: p.GetName(), Status: v1alpha2.ProbeStatus_PROBE_STATUS_UNKNOWN})
	}
	return &v1alpha2.CreateContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// validateContainer refuses what a node refuses of a container's own fields before it looks at a
// Machine: the environment, files and working directory as Create Machine holds them.
func validateContainer(req *v1alpha2.CreateContainerRequest) error {
	names := map[string]bool{}
	for _, e := range req.GetEnv() {
		if e.GetName() == "" || strings.Contains(e.GetName(), "=") || names[e.GetName()] {
			return invalid(fmt.Sprintf("env: the name %q is empty, holds \"=\" or is given twice", e.GetName()))
		}
		names[e.GetName()] = true
	}
	if err := validateFiles(req.GetFiles()); err != nil {
		return err
	}
	if w := req.GetWorkingDir(); w != "" && !cleanAbsolute(w) {
		return invalid(fmt.Sprintf("working_dir %q is not absolute and clean", w))
	}
	return nil
}

// containerArgv is what a container runs: its command and args, or, with neither, the program
// that waits, or echoes the input of a container that has one.
func containerArgv(req *v1alpha2.CreateContainerRequest) []string {
	argv := slices.Concat(req.GetCommand(), req.GetArgs())
	switch {
	case len(argv) > 0:
	case req.GetStdin() || req.GetTerminal() != nil:
		argv = []string{ProgramCopy}
	default:
		argv = []string{ProgramWait}
	}
	return argv
}

// StartContainer implements v1alpha2.RuntimeServiceServer. The fake's process is one of the
// programs of exec.go, named by the first element of the container's command and args; a command
// that names none leaves the container Exited, its exit NOT_STARTED with the reason.
func (s *Server) StartContainer(_ context.Context, req *v1alpha2.StartContainerRequest) (*v1alpha2.StartContainerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.podMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	c, err := m.container(req.GetName())
	if err != nil {
		return nil, err
	}
	switch c.pb.GetState() {
	case v1alpha2.ContainerState_CONTAINER_STATE_RUNNING:
		return &v1alpha2.StartContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
	case v1alpha2.ContainerState_CONTAINER_STATE_EXITED:
		if !c.forgotten {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container "+req.GetName()+" has exited; a restart is a new container")
		}
		if err := needRunning(m); err != nil {
			return nil, err
		}
		// The Machine's VM ended under it and has started again: the container starts anew on
		// the writable layer it kept.
		c.forgotten = false
		c.pb.State, c.pb.Exit, c.pb.EndedAt = v1alpha2.ContainerState_CONTAINER_STATE_CREATED, nil, nil
		delete(c.execs, entrypointExec)
	}
	if err := needRunning(m); err != nil {
		return nil, err
	}
	if _, _, err := resolveUser(c.user); err != nil {
		return nil, err
	}
	s.startContainerProcess(m, c)
	c.pb.StartedAt = timestamppb.New(s.now())
	m.settleContainers(s.now())
	return &v1alpha2.StartContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// startContainerProcess starts the container's process as its exec "entrypoint". s.mu is held.
func (s *Server) startContainerProcess(m *machine, c *podContainer) {
	asked := &v1alpha2.ExecRequest{
		MachineId: m.pb.GetId(), Container: c.pb.GetName(), ExecId: entrypointExec, Command: containerArgv(c.created),
		Stdin: c.created.GetStdin(), Terminal: proto.CloneOf(c.created.GetTerminal()),
	}
	e := &guestExec{
		record: &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_STARTED},
		asked:  asked, stdin: asked.GetStdin(), tty: asked.GetTerminal() != nil,
	}
	run, err := s.execRun(&c.guestScope, asked)
	reason := ""
	if err != nil {
		reason = err.Error()
	} else {
		reason = s.startProgram(&c.guestScope, e, asked, run)
	}
	if reason != "" {
		e.record = &v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: reason}
	}
	c.execs[entrypointExec] = e
	c.pb.State = v1alpha2.ContainerState_CONTAINER_STATE_RUNNING
	if reason != "" {
		c.pb.State = v1alpha2.ContainerState_CONTAINER_STATE_EXITED
		c.pb.Exit = proto.CloneOf(e.record)
	}
}

// StopContainer implements v1alpha2.RuntimeServiceServer. With no guest the grace period passes
// with nothing to wait for: a signal that ends a program of the fake (SIGHUP, SIGINT, SIGQUIT,
// SIGKILL and SIGTERM) ends the process with it, and any other is followed by the kill.
func (s *Server) StopContainer(_ context.Context, req *v1alpha2.StopContainerRequest) (*v1alpha2.StopContainerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.podMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	c, err := m.container(req.GetName())
	if err != nil {
		return nil, err
	}
	if c.pb.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
		if err := needRunning(m); err != nil {
			return nil, err
		}
		signal := cmp.Or(req.GetSignal(), 15)
		if e := c.execs[entrypointExec]; e.running() {
			switch signal {
			case 1, 2, 3, 9, 15:
				e.end(0, signal, false)
			default:
				e.end(0, 9, false)
			}
		}
		m.settleContainers(s.now())
	}
	return &v1alpha2.StopContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// DeleteContainer implements v1alpha2.RuntimeServiceServer: the container, its root and its
// probes' results go, and a container that does not exist is a success.
func (s *Server) DeleteContainer(_ context.Context, req *v1alpha2.DeleteContainerRequest) (*v1alpha2.DeleteContainerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.podMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	c, ok := m.containers[req.GetName()]
	if !ok {
		return &v1alpha2.DeleteContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
	}
	if c.pb.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container "+req.GetName()+" is running; stop it first")
	}
	delete(m.containers, req.GetName())
	m.pb.Containers = slices.DeleteFunc(m.pb.Containers, func(x *v1alpha2.Container) bool { return x.GetName() == req.GetName() })
	m.pb.Probes = slices.DeleteFunc(m.pb.Probes, func(p *v1alpha2.ProbeResult) bool { return p.GetContainer() == req.GetName() })
	return &v1alpha2.DeleteContainerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// restoreContainers gives a Machine restored from a snapshot its containers: each as the snapshot
// reported it, from the requests that made them, a running one with its process started again.
// pb is the restored Machine's report, whose containers it points at.
func (s *Server) restoreContainers(m *machine, requests map[string]*v1alpha2.CreateContainerRequest) {
	m.containers = map[string]*podContainer{}
	for _, pb := range m.pb.GetContainers() {
		c := newPodContainer(requests[pb.GetName()])
		c.pb = pb
		m.containers[pb.GetName()] = c
		if pb.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
			s.startContainerProcess(m, c)
		}
	}
}

package runtimeapifake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// machine is a Machine the fake node holds: what Inspect reports and the request that made it,
// which a repeat is compared with.
type machine struct {
	pb      *v1alpha2.Machine
	created proto.Message
	request string
	// console is closed when the Machine's VMM ends, which ends its console sessions; nil while
	// no session has opened since the VMM started.
	console chan struct{}
	// run and memory name the run and its shared memory; empty until the memory is opened.
	run, memory string
	// guestScope is the guest's own root: for an image-form Machine its one root, for a Pod-form
	// one what lies outside every container.
	guestScope
	fence *fence
	// containers are the containers of a Pod-form Machine, by name; their reports are in pb.
	containers map[string]*podContainer
}

// guestScope is one root of a guest the calls reach: the guest's own, or a container's.
type guestScope struct {
	// user is the user the entrypoint runs as, in the form Create Machine takes it.
	user string
	// env is the environment as Create Machine recorded it or the last Start gave it.
	env map[string]string
	// workingDir and imageDigest are what a command takes its defaults from, below env and user.
	workingDir, imageDigest string
	// files is the filesystem, which the file calls reach while the Machine is Running.
	files *guestFiles
	// execs are the commands the guest was asked to run, by exec identifier.
	execs map[string]*guestExec
	// plugins are the plugins the guest merged at the last Apply plugins, and serviceStarts how
	// often each "<plugin>/<service>" started; a Machine that leaves Running merges none.
	plugins       []*v1alpha2.Plugin
	serviceStarts map[string]int
}

func newScope(user string, env map[string]string, workingDir, imageDigest string) guestScope {
	return guestScope{user: user, env: env, workingDir: workingDir, imageDigest: imageDigest, files: newGuestFiles(), execs: map[string]*guestExec{}}
}

func (m *machine) running() bool {
	return m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING || m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED
}

func timestampOf(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// setState moves a Machine to a state and emits the change. s.mu is held.
func (s *Server) setState(m *machine, state v1alpha2.MachineState) {
	if m.pb.GetState() == state {
		return
	}
	m.pb.State = state
	m.pb.VmmVersion = ""
	if m.running() {
		m.pb.VmmVersion = DriverVersion
	}
	switch state {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		if m.pb.GetGuestAgent() == nil && m.pb.GetOsBoot() == nil {
			m.pb.GuestAgent = &v1alpha2.GuestAgent{Version: AgentVersion, Features: []string{featureTerminal, featurePlugins, featureProcessGroup, featureWholeRead}}
			if m.pb.GetPod() != nil {
				m.pb.GuestAgent.Features = append(m.pb.GuestAgent.Features, featureContainers, featureClaims)
			}
		}
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
	default:
		m.run, m.memory = "", ""
		s.giveClaims(m.pb)
		m.endContainers(s.now())
		m.cutShort("the Machine left Running")
		for _, sc := range m.scopes() {
			sc.plugins = nil
		}
		if m.console != nil {
			close(m.console)
			m.console = nil
		}
	}
	s.emitState(m.pb.GetId(), state)
}

// checkMachineID refuses an identifier that cannot name what a node derives from it: a directory
// entry and the root disk "<id>-root" (runtime-api.md, Calling rules).
func checkMachineID(id string) error {
	root := id + "-root"
	switch {
	case id == "" || id == "." || id == "..":
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, fmt.Sprintf("the Machine identifier %q cannot name a directory entry", id))
	case strings.ContainsAny(id, "/\x00"), strings.HasPrefix(root, "tmp-"), len(root) > 255:
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, fmt.Sprintf("the Machine identifier %q makes the root disk name %q, which is not a disk identifier", id, root))
	}
	return nil
}

// lookup returns the Machine of the identifier or not found. s.mu is held.
func (s *Server) lookup(id string) (*machine, error) {
	m, ok := s.machines[id]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no Machine "+id)
	}
	return m, nil
}

// repeat answers a creating call under an identifier a Machine already has: the Machine when the
// request ID and the request are the same, a conflict otherwise. s.mu is held.
func repeat(m *machine, requestID string, req proto.Message) (*v1alpha2.Machine, error) {
	if m.request != requestID || !proto.Equal(m.created, req) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "Machine "+m.pb.GetId()+" exists with another request ID or other parameters")
	}
	return proto.CloneOf(m.pb), nil
}

// CreateMachine implements v1alpha2.RuntimeServiceServer, for the image form: the fake offers no
// boot set, so an OS-form request names a set the node does not offer.
func (s *Server) CreateMachine(_ context.Context, req *v1alpha2.CreateMachineRequest) (*v1alpha2.CreateMachineResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, err.Error())
	}
	if err := checkMachineID(req.GetMachineId()); err != nil {
		return nil, err
	}
	if err := validateSpec(req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.machines[req.GetMachineId()]; ok {
		pb, err := repeat(m, req.GetRequestId(), req)
		if err != nil {
			return nil, err
		}
		return &v1alpha2.CreateMachineResponse{Machine: pb}, nil
	}
	if err := s.checkHostDirectory(req); err != nil {
		return nil, err
	}
	address, routed, err := s.network(req.GetRequestedIpv4(), req.GetRequestedIpv6(), req.GetRoutedPrefixes())
	if err != nil {
		return nil, err
	}
	osForm := req.GetOsBoot() != nil
	if osForm {
		if _, ok := s.bootSets[req.GetOsBoot().GetBootSet()]; !ok {
			return nil, invalid("the node offers no boot set " + req.GetOsBoot().GetBootSet())
		}
	} else if req.GetPod() != nil {
		// A Pod-form Machine has no image, and an image volume's image is the node's.
		for _, v := range req.GetPod().GetVolumes() {
			if _, ok := s.images[v.GetImageDigest()]; v.GetMedium() == v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE && !ok {
				return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "image "+v.GetImageDigest()+" of volume "+v.GetName()+" is not on the node")
			}
		}
	} else if _, ok := s.images[req.GetImageDigest()]; !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "image "+req.GetImageDigest()+" is not on the node")
	}
	if len(req.GetDisks()) > 0 && !s.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot attach a disk: it lacks the hotplug capability")
	}
	root := req.GetMachineId() + "-root"
	if _, ok := s.disks[root]; ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "disk "+root+" exists")
	}
	for _, a := range req.GetDisks() {
		if err := s.attachable(req.GetMachineId(), a.GetDiskId()); err != nil {
			return nil, err
		}
		if a.GetMountPath() != "" && s.disks[a.GetDiskId()].pb.GetFilesystem() != v1alpha2.Filesystem_FILESYSTEM_EXT4 {
			return nil, invalid("disk " + a.GetDiskId() + " has no ext4 to mount at " + a.GetMountPath())
		}
	}
	m := &machine{pb: describe(req), guestScope: newScope(req.GetUser(), envOf(req.GetEnv()), req.GetWorkingDir(), req.GetImageDigest()), created: proto.CloneOf(req), request: req.GetRequestId(), containers: map[string]*podContainer{}}
	if address != "" {
		m.pb.Addresses = []string{address}
	}
	m.pb.RoutedPrefixes = routed
	if h := req.GetHostDirectory(); h != nil {
		m.pb.HostDirectory = &v1alpha2.HostDirectory{Path: h.GetPath(), MountPath: h.GetMountPath(), Uid: s.hostOwner[0], Gid: s.hostOwner[1]}
	}
	if req.GetFenced() {
		m.fence = &fence{machineID: req.GetMachineId()}
	}
	s.machines[req.GetMachineId()] = m
	if !osForm {
		s.disks[root] = &disk{pb: &v1alpha2.Disk{Id: root, SizeBytes: req.GetRootDiskBytes(), HolderMachineId: req.GetMachineId(), Filesystem: v1alpha2.Filesystem_FILESYSTEM_EXT4}}
	}
	for _, a := range req.GetDisks() {
		s.disks[a.GetDiskId()].pb.HolderMachineId = req.GetMachineId()
	}
	s.emitState(req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_CREATED)
	return &v1alpha2.CreateMachineResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// validateSpec refuses what this node cannot give a Machine before anything is taken.
func validateSpec(req *v1alpha2.CreateMachineRequest) error {
	if err := v1alpha2.CheckPodForm(req); err != nil {
		return invalid(err.Error())
	}
	if req.GetPod() != nil {
		// The Pod form's own rules were checked above.
	} else if req.GetOsBoot() != nil {
		if err := validateOSForm(req); err != nil {
			return err
		}
	} else {
		switch {
		case req.GetImageDigest() == "":
			return invalid("the image digest is empty")
		case req.GetRootDiskBytes() == 0:
			return invalid("the root disk size is zero")
		}
	}
	switch {
	case req.GetResources().GetCpuCount() == 0 || req.GetResources().GetMemoryBytes() == 0:
		return invalid("the Machine needs at least one vCPU and some memory")
	case req.GetResources().GetCpuCount() > MaxVCPUs || req.GetResourceCeiling().GetCpuCount() > MaxVCPUs:
		return invalid(fmt.Sprintf("the Driver accepts at most %d vCPUs", MaxVCPUs))
	case req.GetKernel() != "" && req.GetKernel() != KernelName:
		return invalid("the node offers no kernel " + req.GetKernel())
	}
	if req.GetCgroup() != "" {
		if _, err := v1alpha2.CgroupPath(req.GetCgroup()); err != nil {
			return invalid("cgroup: " + err.Error())
		}
	}
	if c := req.GetResourceCeiling(); c != nil {
		if (c.GetCpuCount() != 0 && c.GetCpuCount() < req.GetResources().GetCpuCount()) || (c.GetMemoryBytes() != 0 && c.GetMemoryBytes() < req.GetResources().GetMemoryBytes()) {
			return invalid("the resources are above the resource ceiling")
		}
	}
	if err := req.GetNetworkPolicy().Validate(); err != nil {
		return invalid(err.Error())
	}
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
	if err := v1alpha2.ValidateProbes(req.GetProbes()); err != nil {
		return invalid(err.Error())
	}
	return nil
}

// describe is the Machine a create request makes, in Created. Its values and file contents are
// not kept on it: a Machine reports the names of its env and each file's path, mode, owner and size.
func describe(req *v1alpha2.CreateMachineRequest) *v1alpha2.Machine {
	pb := &v1alpha2.Machine{
		Id:              req.GetMachineId(),
		State:           v1alpha2.MachineState_MACHINE_STATE_CREATED,
		Driver:          &v1alpha2.Driver{Name: DriverName, Version: DriverVersion},
		Disks:           cloneAll(req.GetDisks()),
		Resources:       proto.CloneOf(req.GetResources()),
		RootDiskBytes:   req.GetRootDiskBytes(),
		NetworkPolicy:   proto.CloneOf(req.GetNetworkPolicy()),
		ResourceCeiling: ceilingOf(req.GetResources(), req.GetResourceCeiling()),
		Kernel:          KernelName,
		ImageDigest:     req.GetImageDigest(),
		WorkingDir:      req.GetWorkingDir(),
		RestartOnBoot:   req.GetRestartOnBoot(),
		Fenced:          req.GetFenced(),
		Annotations:     req.GetAnnotations(),
		Cgroup:          req.GetCgroup(),
	}
	if pb.NetworkPolicy == nil {
		pb.NetworkPolicy = &v1alpha2.NetworkPolicy{}
	}
	if req.GetOsBoot() != nil {
		pb.OsBoot = proto.CloneOf(req.GetOsBoot())
		pb.Kernel = ""
	}
	pb.Pod = proto.CloneOf(req.GetPod())
	for _, e := range req.GetEnv() {
		pb.EnvNames = append(pb.EnvNames, e.GetName())
	}
	for _, f := range req.GetFiles() {
		pb.Files = append(pb.Files, &v1alpha2.FileInfo{Path: f.GetPath(), Mode: f.GetMode(), Uid: f.GetUid(), Gid: f.GetGid(), SizeBytes: uint64(len(f.GetContent()))})
	}
	for _, p := range req.GetProbes() {
		pb.Probes = append(pb.Probes, &v1alpha2.ProbeResult{Name: p.GetName(), Status: v1alpha2.ProbeStatus_PROBE_STATUS_UNKNOWN})
	}
	return pb
}

func cloneAll[M proto.Message](in []M) []M {
	out := make([]M, 0, len(in))
	for _, m := range in {
		out = append(out, proto.CloneOf(m))
	}
	return out
}

// StartMachine implements v1alpha2.RuntimeServiceServer. With no VMM and no guest, a start that
// its preconditions allow reaches Running at once.
func (s *Server) StartMachine(_ context.Context, req *v1alpha2.StartMachineRequest) (*v1alpha2.StartMachineResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	switch m.pb.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		if req.GetRunUpdate() != nil {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a Running Machine takes no run update the fake could compare with its record")
		}
		if h := req.GetHardware(); h != nil && !proto.Equal(h, hardwareOrNone(m.pb.GetHardware())) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is Running; other hardware takes a stop and a start")
		}
		return &v1alpha2.StartMachineResponse{Machine: proto.CloneOf(m.pb)}, nil
	case v1alpha2.MachineState_MACHINE_STATE_CREATED, v1alpha2.MachineState_MACHINE_STATE_STOPPED:
	default:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+m.pb.GetState().String()+", not Created or Stopped")
	}
	if err := s.startable(m); err != nil {
		return nil, err
	}
	if h := req.GetHardware(); h.GetNestedVirtualization() && !s.capable(v1alpha2.Capability_CAPABILITY_NESTED_VIRTUALIZATION) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot give nested virtualization")
	}
	if err := s.takeClaims(m.pb); err != nil {
		return nil, err
	}
	if h := req.GetHardware(); h != nil {
		m.pb.Hardware = nil
		if h.GetNestedVirtualization() {
			m.pb.Hardware = proto.CloneOf(h)
		}
	}
	if u := req.GetRunUpdate(); u != nil {
		m.pb.EnvNames = nil
		m.env = envOf(u.GetEnv())
		for _, e := range u.GetEnv() {
			m.pb.EnvNames = append(m.pb.EnvNames, e.GetName())
		}
		m.pb.Files = nil
		for _, f := range u.GetFiles() {
			m.pb.Files = append(m.pb.Files, &v1alpha2.FileInfo{Path: f.GetPath(), Mode: f.GetMode(), Uid: f.GetUid(), Gid: f.GetGid(), SizeBytes: uint64(len(f.GetContent()))})
		}
	}
	if m.pb.GetOsBoot() == nil {
		m.pb.KernelDigest = KernelDigest
	}
	if m.pb.GetOsBoot() == nil && m.pb.GetPod() == nil {
		uid, gid, err := resolveUser(m.user)
		if err != nil {
			return nil, err
		}
		m.pb.EntrypointUid, m.pb.EntrypointGid = &uid, &gid
	}
	m.pb.LastFailureReason = ""
	m.pb.FenceLapsedAt = nil
	m.pb.EntrypointEnd = nil
	s.setState(m, v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	return &v1alpha2.StartMachineResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// startable refuses a start or a restore while the node's deadline, or the Machine's own fence,
// is not armed (runtime-api.md, Fencing deadline). s.mu is held; m is nil for a restore.
func (s *Server) startable(m *machine) error {
	if !s.deadline.armed() {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the node's deadline is not armed")
	}
	if m != nil && m.fence != nil && !m.fence.armed() {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the Machine's own fence is not armed")
	}
	return nil
}

// StopMachine implements v1alpha2.RuntimeServiceServer. With no guest, the grace period passes
// with nothing to wait for.
func (s *Server) StopMachine(_ context.Context, req *v1alpha2.StopMachineRequest) (*v1alpha2.StopMachineResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	switch m.pb.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_CREATED, v1alpha2.MachineState_MACHINE_STATE_STOPPED:
	default:
		s.setState(m, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	}
	return &v1alpha2.StopMachineResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// PauseMachine implements v1alpha2.RuntimeServiceServer.
func (s *Server) PauseMachine(_ context.Context, req *v1alpha2.PauseMachineRequest) (*v1alpha2.PauseMachineResponse, error) {
	pb, err := s.move(req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_RUNNING, v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	return &v1alpha2.PauseMachineResponse{Machine: pb}, err
}

// ResumeMachine implements v1alpha2.RuntimeServiceServer.
func (s *Server) ResumeMachine(_ context.Context, req *v1alpha2.ResumeMachineRequest) (*v1alpha2.ResumeMachineResponse, error) {
	pb, err := s.move(req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_PAUSED, v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	return &v1alpha2.ResumeMachineResponse{Machine: pb}, err
}

// move moves a Machine from one state to another, succeeding with no change when it is already in
// the target state and failing a precondition in any other.
func (s *Server) move(id string, from, to v1alpha2.MachineState) (*v1alpha2.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	switch m.pb.GetState() {
	case to:
	case from:
		if to == v1alpha2.MachineState_MACHINE_STATE_RUNNING {
			s.raiseClaims(m.pb)
		}
		s.setState(m, to)
	default:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" is "+m.pb.GetState().String()+", not "+from.String())
	}
	return proto.CloneOf(m.pb), nil
}

// DeleteMachine implements v1alpha2.RuntimeServiceServer: the attached disks are given back and
// the root disk removed, then the record.
func (s *Server) DeleteMachine(_ context.Context, req *v1alpha2.DeleteMachineRequest) (*v1alpha2.DeleteMachineResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[req.GetMachineId()]
	if !ok {
		return &v1alpha2.DeleteMachineResponse{}, nil
	}
	if m.running() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+m.pb.GetState().String()+"; stop it first")
	}
	for _, a := range m.pb.GetDisks() {
		if d, ok := s.disks[a.GetDiskId()]; ok {
			d.pb.HolderMachineId = ""
		}
	}
	delete(s.disks, m.pb.GetId()+"-root")
	if m.fence != nil {
		m.fence.cancel()
	}
	delete(s.machines, m.pb.GetId())
	s.emit(m.pb.GetId(), &v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_MachineDeleted{MachineDeleted: &v1alpha2.MachineDeleted{}}})
	return &v1alpha2.DeleteMachineResponse{}, nil
}

// InspectMachine implements v1alpha2.RuntimeServiceServer.
func (s *Server) InspectMachine(_ context.Context, req *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	return &v1alpha2.InspectMachineResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// ListMachines implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListMachines(context.Context, *v1alpha2.ListMachinesRequest) (*v1alpha2.ListMachinesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &v1alpha2.ListMachinesResponse{}
	for _, m := range sortedValues(s.machines) {
		resp.Machines = append(resp.Machines, proto.CloneOf(m.pb))
	}
	slices.SortFunc(resp.Machines, byID)
	return resp, nil
}

// EndEntrypoint ends the entrypoint of a Running or Paused Machine as its Guest Agent would, the
// VMM ending with it and no call asking it to: the Machine becomes Stopped with the reason a node
// gives and reports end as its entrypoint_end. end is an exec record of status EXITED, NOT_STARTED
// or CUT_SHORT; its exec_id is set to "entrypoint". It is false when the Machine does not exist
// or is in another state.
func (s *Server) EndEntrypoint(machineID string, end *v1alpha2.ExecRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[machineID]
	if !ok {
		return false
	}
	switch m.pb.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING, v1alpha2.MachineState_MACHINE_STATE_PAUSED:
	default:
		return false
	}
	end = proto.CloneOf(end)
	end.ExecId = "entrypoint"
	cause := "the entrypoint ended: " + end.GetReason()
	switch {
	case end.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_EXITED && end.GetTermSignal() != 0:
		cause = fmt.Sprintf("the entrypoint was ended by signal %d", end.GetTermSignal())
	case end.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_EXITED:
		cause = fmt.Sprintf("the entrypoint exited with code %d", end.GetExitCode())
	case end.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED:
		cause = "the entrypoint did not start: " + end.GetReason()
	}
	m.pb.LastFailureReason = "the VMM ended with no call asking it to: " + cause
	m.pb.EntrypointEnd = end
	s.setState(m, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	return true
}

// hardwareOrNone is the hardware a Machine reports, an empty one for none.
func hardwareOrNone(h *v1alpha2.Hardware) *v1alpha2.Hardware {
	if h == nil {
		return &v1alpha2.Hardware{}
	}
	return h
}

package api

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"github.com/garamsh/mica/daemon/internal/fencing"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// timeToWire returns the wire form of t, or nil, the unset field, for the zero
// time.
func timeToWire(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

var protocols = map[v1alpha2.Protocol]machine.Protocol{
	v1alpha2.Protocol_PROTOCOL_TCP:    machine.ProtocolTCP,
	v1alpha2.Protocol_PROTOCOL_UDP:    machine.ProtocolUDP,
	v1alpha2.Protocol_PROTOCOL_ICMP:   machine.ProtocolICMP,
	v1alpha2.Protocol_PROTOCOL_ICMPV6: machine.ProtocolICMPv6,
	v1alpha2.Protocol_PROTOCOL_ANY:    machine.ProtocolAny,
}

var states = map[machine.State]v1alpha2.MachineState{
	machine.StateCreated: v1alpha2.MachineState_MACHINE_STATE_CREATED,
	machine.StateRunning: v1alpha2.MachineState_MACHINE_STATE_RUNNING,
	machine.StatePaused:  v1alpha2.MachineState_MACHINE_STATE_PAUSED,
	machine.StateStopped: v1alpha2.MachineState_MACHINE_STATE_STOPPED,
	machine.StateFaulted: v1alpha2.MachineState_MACHINE_STATE_FAULTED,
}

var phases = map[fencing.Phase]v1alpha2.DeadlinePhase{
	fencing.PhaseUnarmed: v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED,
	fencing.PhaseArmed:   v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED,
	fencing.PhaseExpired: v1alpha2.DeadlinePhase_DEADLINE_PHASE_EXPIRED,
	fencing.PhaseStopped: v1alpha2.DeadlinePhase_DEADLINE_PHASE_STOPPED_EVERYTHING,
}

func resourcesOf(r *v1alpha2.Resources) machine.Resources {
	return machine.Resources{VCPUs: r.GetCpuCount(), MemoryBytes: r.GetMemoryBytes()}
}

func resourcesToWire(r machine.Resources) *v1alpha2.Resources {
	return &v1alpha2.Resources{CpuCount: r.VCPUs, MemoryBytes: r.MemoryBytes}
}

func rulesOf(in []*v1alpha2.NetworkRule) ([]machine.NetworkRule, error) {
	var out []machine.NetworkRule
	for _, r := range in {
		prefix, err := netip.ParsePrefix(r.GetPrefix())
		if err != nil {
			return nil, fmt.Errorf("network rule prefix %q: %w", r.GetPrefix(), err)
		}
		rule := machine.NetworkRule{Prefix: prefix, Protocol: protocols[r.GetProtocol()]}
		for _, p := range r.GetPorts() {
			if p.GetFirst() > 65535 || p.GetLast() > 65535 {
				return nil, fmt.Errorf("port range %d-%d is out of range", p.GetFirst(), p.GetLast())
			}
			rule.Ports = append(rule.Ports, machine.PortRange{First: uint16(p.GetFirst()), Last: uint16(p.GetLast())})
		}
		out = append(out, rule)
	}
	return out, nil
}

func envOf(in []*v1alpha2.EnvVar) []machine.EnvVar {
	var out []machine.EnvVar
	for _, e := range in {
		out = append(out, machine.EnvVar{Name: e.GetName(), Value: e.GetValue()})
	}
	return out
}

func filesOf(in []*v1alpha2.File) []machine.PlacedFile {
	var out []machine.PlacedFile
	for _, f := range in {
		out = append(out, machine.PlacedFile{Path: f.GetPath(), Content: f.GetContent(), Mode: f.GetMode(), UID: f.GetUid(), GID: f.GetGid()})
	}
	return out
}

func specOf(req *v1alpha2.CreateMachineRequest) (machine.Spec, error) {
	if err := v1alpha2.ValidateProbes(req.GetProbes()); err != nil {
		return machine.Spec{}, err
	}
	spec := machine.Spec{
		Image:         machine.ImageDigest(req.GetImageDigest()),
		Resources:     resourcesOf(req.GetResources()),
		Ceiling:       resourcesOf(req.GetResourceCeiling()),
		Kernel:        req.GetKernel(),
		RootDiskBytes: req.GetRootDiskBytes(),
		Command:       req.GetCommand(),
		Args:          req.GetArgs(),
		User:          req.GetUser(),
		WorkingDir:    req.GetWorkingDir(),
		Probes:        probesOf(req.GetProbes()),
	}
	spec.Env, spec.Files = envOf(req.GetEnv()), filesOf(req.GetFiles())
	if os := req.GetOsBoot(); os != nil {
		spec.OS = &machine.OSBoot{BootSet: os.GetBootSet(), CommandLine: os.GetKernelCmdline()}
	}
	for _, d := range req.GetDisks() {
		spec.Disks = append(spec.Disks, machine.DiskAttachment{Disk: machine.DiskID(d.GetDiskId()), ReadOnly: d.GetReadOnly(), MountPath: d.GetMountPath()})
	}
	spec.Pod = podOf(req.GetPod())
	spec.RestartOnBoot = req.GetRestartOnBoot()
	spec.Fenced = req.GetFenced()
	spec.Annotations = req.GetAnnotations()
	spec.Cgroup = req.GetCgroup()
	if d := req.GetHostDirectory(); d != nil {
		spec.HostDirectory = &machine.HostDirectory{Path: d.GetPath(), MountPath: d.GetMountPath()}
	}
	var err error
	if spec.RoutedPrefixes, err = routedOf(req.GetRoutedPrefixes()); err != nil {
		return spec, err
	}
	if spec.RequestedAddresses, err = requestedOf(req.GetRequestedIpv4(), req.GetRequestedIpv6()); err != nil {
		return spec, err
	}
	if spec.Policy.Egress, err = rulesOf(req.GetNetworkPolicy().GetEgress()); err != nil {
		return spec, err
	}
	spec.Policy.Ingress, err = rulesOf(req.GetNetworkPolicy().GetIngress())
	return spec, err
}

// requestedOf parses the addresses a request asks for, one per family, in the
// family its field names (ADR 0069). What an address may be on the node is the
// inside's to say, so only its form is checked here.
func requestedOf(v4, v6 string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, f := range []struct {
		field, value string
		is           func(netip.Addr) bool
		family       string
	}{
		{"requested_ipv4", v4, netip.Addr.Is4, "IPv4"},
		{"requested_ipv6", v6, func(a netip.Addr) bool { return a.Is6() && !a.Is4In6() }, "IPv6"},
	} {
		if f.value == "" {
			continue
		}
		a, err := netip.ParseAddr(f.value)
		if err != nil {
			return nil, fmt.Errorf("%s %q is not an address: %w", f.field, f.value, err)
		}
		if !f.is(a) {
			return nil, fmt.Errorf("%s %q is not an %s address", f.field, f.value, f.family)
		}
		out = append(out, a)
	}
	return out, nil
}

// routedOf parses the routed prefixes of a request, in CIDR form. What a
// prefix may be is the inside's to say, so only its form is checked here.
func routedOf(in []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range in {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("routed prefix %q is not a CIDR prefix: %w", s, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func rulesToWire(in []machine.NetworkRule) []*v1alpha2.NetworkRule {
	var out []*v1alpha2.NetworkRule
	for _, r := range in {
		rule := &v1alpha2.NetworkRule{Prefix: r.Prefix.String()}
		for wire, p := range protocols {
			if p == r.Protocol {
				rule.Protocol = wire
			}
		}
		for _, p := range r.Ports {
			rule.Ports = append(rule.Ports, &v1alpha2.PortRange{First: uint32(p.First), Last: uint32(p.Last)})
		}
		out = append(out, rule)
	}
	return out
}

func machineToWire(m machine.Machine) *v1alpha2.Machine {
	out := &v1alpha2.Machine{
		Id:                string(m.ID),
		State:             states[m.State],
		LastFailureReason: m.FailureReason,
		Driver:            &v1alpha2.Driver{Name: m.Driver.Name, Version: m.Driver.Version, Restores: m.Driver.Restores},
		Resources:         resourcesToWire(m.Resources),
		ResourceCeiling:   resourcesToWire(m.Ceiling),
		RootDiskBytes:     m.RootDiskBytes,
		KernelDigest:      m.KernelDigest,
		Kernel:            m.Kernel,
		ImageDigest:       string(m.Image),
		WorkingDir:        m.WorkingDir,
		Probes:            probeResultsToWire(m.ProbeResults),
		RestartOnBoot:     m.RestartOnBoot,
		Fenced:            m.Fenced,
		FenceLapsedAt:     timeToWire(m.FenceLapsedAt),
		Annotations:       maps.Clone(m.Annotations),
		HostDirectory:     hostDirectoryToWire(m.HostDirectory),
		Cgroup:            m.Cgroup,
		VmmVersion:        m.VMMVersion,
		NetworkPolicy: &v1alpha2.NetworkPolicy{
			Egress:  rulesToWire(m.Policy.Egress),
			Ingress: rulesToWire(m.Policy.Ingress),
		},
	}
	if m.Pod != nil {
		out.Pod = podToWire(m.Pod)
	}
	for _, c := range m.Containers {
		out.Containers = append(out.Containers, containerToWire(c))
	}
	if m.EntrypointEnd != nil {
		out.EntrypointEnd = execRecordToWire(*m.EntrypointEnd)
	}
	if m.OS != nil {
		out.OsBoot = &v1alpha2.OsBoot{BootSet: m.OS.BootSet, KernelCmdline: m.OS.CommandLine}
	}
	if e := m.Entrypoint; e != nil {
		out.EntrypointUid, out.EntrypointGid = &e.UID, &e.GID
	}
	if a := m.Agent; a != nil {
		out.GuestAgent = &v1alpha2.GuestAgent{Version: a.Version, Features: slices.Clone(a.Features)}
	}
	for _, d := range m.Disks {
		out.Disks = append(out.Disks, &v1alpha2.DiskAttachment{DiskId: string(d.Disk), ReadOnly: d.ReadOnly, MountPath: d.MountPath})
	}
	if m.Hardware.NestedVirtualization {
		out.Hardware = &v1alpha2.Hardware{NestedVirtualization: true}
	}
	out.SharedMemoryBytes = m.SharedMemoryBytes
	for _, l := range m.Layers {
		out.Layers = append(out.Layers, &v1alpha2.Layer{Digest: l.Digest, SizeBytes: l.SizeBytes, FilesystemUuid: l.UUID})
	}
	for _, e := range m.Env {
		out.EnvNames = append(out.EnvNames, e.Name)
	}
	for _, f := range m.Files {
		info := f.Info()
		out.Files = append(out.Files, &v1alpha2.FileInfo{Path: info.Path, Mode: info.Mode, Uid: info.UID, Gid: info.GID, SizeBytes: info.SizeBytes})
	}
	for _, a := range m.Network.Addresses {
		out.Addresses = append(out.Addresses, a.String())
	}
	for _, p := range m.Network.RoutedPrefixes {
		out.RoutedPrefixes = append(out.RoutedPrefixes, p.String())
	}
	return out
}

func deadlineToWire(st fencing.Status) *v1alpha2.DeadlineStatus {
	return &v1alpha2.DeadlineStatus{
		Phase:             phases[st.Phase],
		Length:            durationpb.New(st.Length),
		Remaining:         durationpb.New(st.Remaining),
		LastRenewalNumber: st.Renewal,
	}
}

// hostDirectoryToWire is a Machine's host directory as the runtime API reports
// it: the resolved path and the owner's ids (ADR 0110).
func hostDirectoryToWire(d *machine.HostDirectory) *v1alpha2.HostDirectory {
	if d == nil {
		return nil
	}
	return &v1alpha2.HostDirectory{Path: d.Path, MountPath: d.MountPath, Uid: d.UID, Gid: d.GID}
}

package boltstore

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The types below are the form the database holds. They are this package's:
// every field is named by a tag, every enum by a name this file defines, and
// nothing in the stored bytes follows a lifecycle type's field names or a
// constant's position, so a change in package machine cannot change what an
// existing database means (a renamed field stops this file compiling). The
// field names are the ones the first format used, so that what it wrote still
// reads.

type storedRecord struct {
	ID      machine.MachineID `json:"ID"`
	Machine *storedMachine    `json:"Machine"`
	Request storedRequest     `json:"Request"`
}

type storedMachine struct {
	ID    machine.MachineID `json:"ID"`
	State json.RawMessage   `json:"State"`
	// storedSpec is flattened into the Machine, as the first format had it.
	storedSpec
	RootDisk      machine.DiskID `json:"RootDisk"`
	RootDiskUUID  string         `json:"RootDiskUUID"`
	User          storedUser     `json:"User"`
	Network       storedNetwork  `json:"Network"`
	FailureReason string         `json:"FailureReason"`
	// BootMemoryBytes is zero in a record written before it existed.
	BootMemoryBytes uint64 `json:"BootMemoryBytes"`
	// KernelDigest is empty in a record written before it existed.
	KernelDigest string `json:"KernelDigest"`
	// VMMVersion is absent from a record written before it existed (ADR 0211).
	VMMVersion string `json:"VMMVersion,omitempty"`
	// Run is absent from a record written before it existed.
	Run string `json:"Run,omitempty"`
	// StartedInBoot and RestartPending are absent from a record written before
	// they existed (ADR 0062), and from one that holds neither.
	StartedInBoot  string `json:"StartedInBoot,omitempty"`
	RestartPending bool   `json:"RestartPending,omitempty"`
	// EndPending is absent from a record written before it existed (ADR 0226),
	// and from one whose Machine is not waiting for its VMM to end.
	EndPending bool `json:"EndPending,omitempty"`
	// FenceLapsedAt is absent from a record written before it existed (ADR
	// 0064), and from one whose Machine's fence has not ended its VMM.
	FenceLapsedAt time.Time `json:"FenceLapsedAt,omitzero"`
	// Entrypoint is absent from a record written before it existed (ADR 0075),
	// and from one whose Machine's guest has not reported it.
	Entrypoint *storedUser `json:"Entrypoint,omitempty"`
	// EntrypointEnd is absent from a record written before it existed, and
	// from one whose Machine's VMM has not ended on its own since its last
	// start or whose console said nothing of the entrypoint.
	EntrypointEnd *storedExecRecord `json:"EntrypointEnd,omitempty"`
	// Agent is absent from a record written before it existed, and from one
	// whose Machine's agent has not said what it serves (ADR 0118 item 12).
	Agent *storedAgent `json:"Agent,omitempty"`
	// Layers is absent from a record written before it existed (ADR 0180),
	// and from one whose Machine has attached no layer.
	Layers []storedLayer `json:"Layers,omitempty"`
	// SharedMemoryBytes is absent from a record written before it existed, and
	// from one whose Machine shares no memory with the host.
	SharedMemoryBytes uint64 `json:"SharedMemoryBytes,omitempty"`
	SharedMemoryID    string `json:"SharedMemoryID,omitempty"`
	// NestedVirtualization is absent from a record written before it existed
	// (ADR 0180 item 7), and from one whose Machine has none.
	NestedVirtualization bool `json:"NestedVirtualization,omitempty"`
	// Images and Containers are absent from a record written before the Pod
	// form existed (ADR 0193), and from one of any other Machine.
	Images     []storedLayer     `json:"Images,omitempty"`
	Containers []storedContainer `json:"Containers,omitempty"`
	// DeletedLayers is absent from a record of a Machine with none.
	DeletedLayers []string `json:"DeletedLayers,omitempty"`
}

// storedLayer is a plugin layer a Machine has attached.
type storedLayer struct {
	Digest    string `json:"Digest"`
	SizeBytes uint64 `json:"SizeBytes"`
	UUID      string `json:"UUID"`
}

type storedSpec struct {
	Image     machine.ImageDigest `json:"Image"`
	Resources storedResources     `json:"Resources"`
	// Ceiling is zero in a record written before the ceiling existed, and in a
	// request that set none.
	Ceiling       storedResources    `json:"Ceiling"`
	RootDiskBytes uint64             `json:"RootDiskBytes"`
	Disks         []storedAttachment `json:"Disks"`
	Policy        storedPolicy       `json:"Policy"`
	// Kernel is empty in a record written before kernels had names.
	Kernel string `json:"Kernel"`
	// The run configuration is absent in a record written before it existed,
	// which boots with the image's own. Env values and file content may be
	// secret: they are held here, in the database file only the daemon reads.
	Command []string     `json:"Command,omitempty"`
	Args    []string     `json:"Args,omitempty"`
	Env     []storedEnv  `json:"Env,omitempty"`
	User    string       `json:"RunUser,omitempty"`
	Files   []storedFile `json:"Files,omitempty"`
	// WorkingDir is empty for the image's.
	WorkingDir string `json:"WorkingDir,omitempty"`
	// Probes is absent from a record written before probes were kept, and from
	// one whose Machine has none.
	Probes []storedProbe `json:"Probes,omitempty"`
	// OS is absent from a record of the image form, and from one written before
	// the OS form existed (ADR 0058).
	OS *storedOS `json:"OS,omitempty"`
	// RoutedPrefixes is absent from a record written before routed prefixes
	// existed (ADR 0061), and from one whose Machine has none.
	RoutedPrefixes []netip.Prefix `json:"RoutedPrefixes,omitempty"`
	// RequestedAddresses is absent from a record written before they existed
	// (ADR 0069), and from one whose Machine asked for none.
	RequestedAddresses []netip.Addr `json:"RequestedAddresses,omitempty"`
	// RestartOnBoot is absent from a record written before it existed (ADR
	// 0062), and from one whose Machine does not have it.
	RestartOnBoot bool `json:"RestartOnBoot,omitempty"`
	// Fenced is absent from a record written before it existed (ADR 0064), and
	// from one whose Machine has no fence of its own.
	Fenced bool `json:"Fenced,omitempty"`
	// Annotations is absent from a record written before they existed (ADR
	// 0073), and from one whose Machine has none.
	Annotations map[string]string `json:"Annotations,omitempty"`
	// HostDirectory is absent from a record written before it existed (ADR
	// 0110), and from one whose Machine has none.
	HostDirectory *storedHostDirectory `json:"HostDirectory,omitempty"`
	// Cgroup is absent from a record written before it existed, and from one
	// whose Machine was created with none.
	Cgroup string `json:"Cgroup,omitempty"`
	// Hostname is absent from a record written before it existed (ADR 0172),
	// and from one whose Machine kept its snapshot's identity or was created.
	Hostname string `json:"Hostname,omitempty"`
	// Pod is absent from a record of any Machine but a Pod-form one (ADR 0193).
	Pod *storedPod `json:"Pod,omitempty"`
}

// storedHostDirectory is a Machine's host directory as it is written.
type storedHostDirectory struct {
	Path      string
	MountPath string
	UID, GID  uint32
}

func storeHostDirectory(d *machine.HostDirectory) *storedHostDirectory {
	if d == nil {
		return nil
	}
	return &storedHostDirectory{Path: d.Path, MountPath: d.MountPath, UID: d.UID, GID: d.GID}
}

func loadHostDirectory(d *storedHostDirectory) *machine.HostDirectory {
	if d == nil {
		return nil
	}
	return &machine.HostDirectory{Path: d.Path, MountPath: d.MountPath, UID: d.UID, GID: d.GID}
}

// storedOS is the OS form of a Machine as it is written.
type storedOS struct {
	BootSet     string `json:"BootSet"`
	CommandLine string `json:"CommandLine,omitempty"`
}

// storedProbe is a probe as it is written: the kind by name, the durations in
// nanoseconds. A zero duration or threshold is one the request left unset.
type storedProbe struct {
	Name             string          `json:"Name"`
	Kind             json.RawMessage `json:"Kind"`
	Argv             []string        `json:"Argv,omitempty"`
	Port             uint32          `json:"Port,omitempty"`
	Path             string          `json:"Path,omitempty"`
	Scheme           string          `json:"Scheme,omitempty"`
	InitialDelay     int64           `json:"InitialDelayNanos,omitempty"`
	Period           int64           `json:"PeriodNanos,omitempty"`
	Timeout          int64           `json:"TimeoutNanos,omitempty"`
	SuccessThreshold uint32          `json:"SuccessThreshold,omitempty"`
	FailureThreshold uint32          `json:"FailureThreshold,omitempty"`
}

type storedEnv struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

type storedFile struct {
	Path    string `json:"Path"`
	Content []byte `json:"Content"`
	Mode    uint32 `json:"Mode"`
	UID     uint32 `json:"UID"`
	GID     uint32 `json:"GID"`
}

type storedResources struct {
	VCPUs       uint32 `json:"VCPUs"`
	MemoryBytes uint64 `json:"MemoryBytes"`
}

type storedAttachment struct {
	Disk      machine.DiskID `json:"Disk"`
	ReadOnly  bool           `json:"ReadOnly"`
	MountPath string         `json:"MountPath,omitempty"`
}

type storedPolicy struct {
	Egress  []storedRule `json:"Egress"`
	Ingress []storedRule `json:"Ingress"`
}

type storedRule struct {
	Prefix   netip.Prefix    `json:"Prefix"`
	Protocol json.RawMessage `json:"Protocol"`
	Ports    []storedPorts   `json:"Ports"`
}

type storedPorts struct {
	First uint16 `json:"First"`
	Last  uint16 `json:"Last"`
}

type storedUser struct {
	UID uint32 `json:"UID"`
	GID uint32 `json:"GID"`
}

type storedNetwork struct {
	MAC       string       `json:"MAC"`
	Addresses []netip.Addr `json:"Addresses"`
	Gateways  []netip.Addr `json:"Gateways"`
	Resolvers []netip.Addr `json:"Resolvers"`
	// RoutedPrefixes is absent as RoutedPrefixes of the spec is.
	RoutedPrefixes []netip.Prefix `json:"RoutedPrefixes,omitempty"`
}

type storedRequest struct {
	ID       machine.RequestID  `json:"ID"`
	Snapshot machine.SnapshotID `json:"Snapshot"`
	Spec     storedSpec         `json:"Spec"`
	Failure  *failureJSON       `json:"Failure"`
	// FailedAt is the Unix time in nanoseconds a failure that left no Machine
	// was recorded at, absent on success and from a record written before it
	// was kept (ADR 0164).
	FailedAt int64 `json:"FailedAt,omitempty"`
	// Claims is absent from a record of any other request than a restore that
	// named claim volumes, and from one written before they existed.
	Claims []storedClaimPath `json:"Claims,omitempty"`
	// Interrupted is absent but from the record of a restore that has not ended
	// or left its root disk.
	Interrupted bool `json:"Interrupted,omitempty"`
	// Restoring is absent but from the record of a restore that has not ended,
	// and from one written before it was kept.
	Restoring *storedMachine `json:"Restoring,omitempty"`
}

type failureJSON struct {
	Kind   string `json:"Kind"`
	Reason string `json:"Reason"`
	// StaleVolume is absent but for a restore a claim volume refused (ADR 0221).
	StaleVolume string `json:"StaleVolume,omitempty"`
}

// storedAgent is what a Machine's Guest Agent said of itself at its boot.
type storedAgent struct {
	Version  string   `json:"Version"`
	Features []string `json:"Features,omitempty"`
}

// storedTerminal is a terminal's window size.
type storedTerminal struct {
	Rows    uint32 `json:"Rows"`
	Columns uint32 `json:"Columns"`
}

type storedExec struct {
	Machine  machine.MachineID `json:"Machine"`
	ID       machine.ExecID    `json:"ID"`
	Request  machine.RequestID `json:"Request"`
	Spec     storedExecSpec    `json:"Spec"`
	Record   storedExecRecord  `json:"Record"`
	Answered bool              `json:"Answered"`
}

type storedExecSpec struct {
	Command    []string          `json:"Command"`
	Env        map[string]string `json:"Env"`
	WorkingDir string            `json:"WorkingDir"`
	User       string            `json:"User,omitempty"`
	// Stdin and TimeoutSeconds are absent from an entry written before they existed, which read
	// as a command with no input and no time limit, as it was.
	Stdin          bool   `json:"Stdin,omitempty"`
	TimeoutSeconds uint32 `json:"TimeoutSeconds,omitempty"`
	// Terminal is absent from an entry written before it existed, and from one
	// whose command ran on pipes.
	Terminal *storedTerminal `json:"Terminal,omitempty"`
	// Container is absent from an entry written before the Pod form existed,
	// and from one of a command that ran in the guest's own root.
	Container string `json:"Container,omitempty"`
	// HoldOutput is absent from an entry written before it existed, and from one
	// of a command that does not wait for its reader.
	HoldOutput bool `json:"HoldOutput,omitempty"`
	// ProcessGroup is absent from an entry written before it existed, and from
	// one of a command without one.
	ProcessGroup   bool     `json:"ProcessGroup,omitempty"`
	AdditionalGIDs []uint32 `json:"AdditionalGIDs,omitempty"`
}

type storedExecRecord struct {
	ID         machine.ExecID  `json:"ID"`
	Status     json.RawMessage `json:"Status"`
	Reason     string          `json:"Reason"`
	ExitCode   int32           `json:"ExitCode"`
	TermSignal int32           `json:"TermSignal"`
	EndedAt    time.Time       `json:"EndedAt,omitzero"`
	// TimedOut is absent from an entry written before it existed, which read as false.
	TimedOut bool `json:"TimedOut,omitempty"`
}

// enum is the stored names of one lifecycle enum. A value is written as its
// name. A name read that is not one of these is an error, and so is a number
// that the first format could not have written: the record is then unreadable
// and nothing is guessed. legacy is what each number the first format wrote
// meant; it is written out here, not taken from the constants, so a reordering
// of them leaves it as it was.
type enum[T comparable] struct {
	what   string
	names  map[T]string
	legacy map[int]T
}

func (e enum[T]) encode(v T) (json.RawMessage, error) {
	name, ok := e.names[v]
	if !ok {
		return nil, fmt.Errorf("%s %v has no stored name", e.what, v)
	}
	return json.Marshal(name)
}

func (e enum[T]) decode(raw json.RawMessage) (T, error) {
	var zero T
	var name string
	if err := json.Unmarshal(raw, &name); err == nil {
		for v, n := range e.names {
			if n == name {
				return v, nil
			}
		}
		return zero, fmt.Errorf("the record names the unknown %s %q", e.what, name)
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		if v, ok := e.legacy[n]; ok {
			return v, nil
		}
		return zero, fmt.Errorf("the record holds the unknown %s number %d", e.what, n)
	}
	return zero, fmt.Errorf("the record holds no %s", e.what)
}

var (
	states = enum[machine.State]{
		what: "Machine state",
		names: map[machine.State]string{
			machine.StateCreated: "created",
			machine.StateRunning: "running",
			machine.StatePaused:  "paused",
			machine.StateStopped: "stopped",
			machine.StateFaulted: "faulted",
		},
		legacy: map[int]machine.State{
			0: machine.StateCreated,
			1: machine.StateRunning,
			2: machine.StatePaused,
			3: machine.StateStopped,
			4: machine.StateFaulted,
		},
	}
	protocols = enum[machine.Protocol]{
		what: "protocol",
		names: map[machine.Protocol]string{
			machine.ProtocolAny:    "any",
			machine.ProtocolTCP:    "tcp",
			machine.ProtocolUDP:    "udp",
			machine.ProtocolICMP:   "icmp",
			machine.ProtocolICMPv6: "icmpv6",
		},
		legacy: map[int]machine.Protocol{
			0: machine.ProtocolAny,
			1: machine.ProtocolTCP,
			2: machine.ProtocolUDP,
			3: machine.ProtocolICMP,
			4: machine.ProtocolICMPv6,
		},
	}
	probeKinds = enum[machine.ProbeKind]{
		what: "probe kind",
		names: map[machine.ProbeKind]string{
			machine.ProbeExec:    "exec",
			machine.ProbeTCP:     "tcp",
			machine.ProbeHTTPGet: "http_get",
		},
	}
	execStatuses = enum[machine.ExecStatus]{
		what: "exec status",
		names: map[machine.ExecStatus]string{
			machine.ExecNotStarted: "not-started",
			machine.ExecStarted:    "started",
			machine.ExecExited:     "exited",
			machine.ExecCutShort:   "cut-short",
		},
		legacy: map[int]machine.ExecStatus{
			0: machine.ExecNotStarted,
			1: machine.ExecStarted,
			2: machine.ExecExited,
			3: machine.ExecCutShort,
		},
	}
)

// mapSlice converts a slice, keeping a nil one nil.
func mapSlice[S, T any](in []S, f func(S) (T, error)) ([]T, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]T, len(in))
	for i, v := range in {
		var err error
		if out[i], err = f(v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func infallible[S, T any](f func(S) T) func(S) (T, error) {
	return func(v S) (T, error) { return f(v), nil }
}

func storeSpec(s machine.Spec) (storedSpec, error) {
	disks, _ := mapSlice(s.Disks, infallible(func(a machine.DiskAttachment) storedAttachment {
		return storedAttachment{Disk: a.Disk, ReadOnly: a.ReadOnly, MountPath: a.MountPath}
	}))
	env, _ := mapSlice(s.Env, infallible(func(e machine.EnvVar) storedEnv { return storedEnv{Name: e.Name, Value: e.Value} }))
	files, _ := mapSlice(s.Files, infallible(func(f machine.PlacedFile) storedFile {
		return storedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID}
	}))
	probes, err := mapSlice(s.Probes, storeProbe)
	if err != nil {
		return storedSpec{}, err
	}
	egress, err := mapSlice(s.Policy.Egress, storeRule)
	if err != nil {
		return storedSpec{}, err
	}
	ingress, err := mapSlice(s.Policy.Ingress, storeRule)
	if err != nil {
		return storedSpec{}, err
	}
	pod, err := storePod(s.Pod)
	if err != nil {
		return storedSpec{}, err
	}
	return storedSpec{
		Pod:                pod,
		Image:              s.Image,
		Resources:          storedResources{VCPUs: s.Resources.VCPUs, MemoryBytes: s.Resources.MemoryBytes},
		Ceiling:            storedResources{VCPUs: s.Ceiling.VCPUs, MemoryBytes: s.Ceiling.MemoryBytes},
		RootDiskBytes:      s.RootDiskBytes,
		Disks:              disks,
		Policy:             storedPolicy{Egress: egress, Ingress: ingress},
		Kernel:             s.Kernel,
		Command:            s.Command,
		Args:               s.Args,
		Env:                env,
		User:               s.User,
		Files:              files,
		WorkingDir:         s.WorkingDir,
		Probes:             probes,
		OS:                 storeOS(s.OS),
		RoutedPrefixes:     s.RoutedPrefixes,
		RequestedAddresses: s.RequestedAddresses,
		RestartOnBoot:      s.RestartOnBoot,
		Fenced:             s.Fenced,
		Annotations:        s.Annotations,
		HostDirectory:      storeHostDirectory(s.HostDirectory),
		Cgroup:             s.Cgroup,
		Hostname:           s.Hostname,
	}, nil
}

func storeOS(o *machine.OSBoot) *storedOS {
	if o == nil {
		return nil
	}
	return &storedOS{BootSet: o.BootSet, CommandLine: o.CommandLine}
}

func loadOS(o *storedOS) *machine.OSBoot {
	if o == nil {
		return nil
	}
	return &machine.OSBoot{BootSet: o.BootSet, CommandLine: o.CommandLine}
}

func storeProbe(p machine.Probe) (storedProbe, error) {
	kind, err := probeKinds.encode(p.Kind)
	if err != nil {
		return storedProbe{}, err
	}
	return storedProbe{
		Name: p.Name, Kind: kind, Argv: p.Argv, Port: p.Port, Path: p.Path, Scheme: p.Scheme,
		InitialDelay: int64(p.InitialDelay), Period: int64(p.Period), Timeout: int64(p.Timeout),
		SuccessThreshold: p.SuccessThreshold, FailureThreshold: p.FailureThreshold,
	}, nil
}

func loadProbe(p storedProbe) (machine.Probe, error) {
	kind, err := probeKinds.decode(p.Kind)
	if err != nil {
		return machine.Probe{}, err
	}
	return machine.Probe{
		Name: p.Name, Kind: kind, Argv: p.Argv, Port: p.Port, Path: p.Path, Scheme: p.Scheme,
		InitialDelay: time.Duration(p.InitialDelay), Period: time.Duration(p.Period), Timeout: time.Duration(p.Timeout),
		SuccessThreshold: p.SuccessThreshold, FailureThreshold: p.FailureThreshold,
	}, nil
}

func storeRule(r machine.NetworkRule) (storedRule, error) {
	protocol, err := protocols.encode(r.Protocol)
	if err != nil {
		return storedRule{}, err
	}
	ports, _ := mapSlice(r.Ports, infallible(func(p machine.PortRange) storedPorts {
		return storedPorts{First: p.First, Last: p.Last}
	}))
	return storedRule{Prefix: r.Prefix, Protocol: protocol, Ports: ports}, nil
}

func (s storedSpec) load() (machine.Spec, error) {
	disks, _ := mapSlice(s.Disks, infallible(func(a storedAttachment) machine.DiskAttachment {
		return machine.DiskAttachment{Disk: a.Disk, ReadOnly: a.ReadOnly, MountPath: a.MountPath}
	}))
	env, _ := mapSlice(s.Env, infallible(func(e storedEnv) machine.EnvVar { return machine.EnvVar{Name: e.Name, Value: e.Value} }))
	files, _ := mapSlice(s.Files, infallible(func(f storedFile) machine.PlacedFile {
		return machine.PlacedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID}
	}))
	probes, err := mapSlice(s.Probes, loadProbe)
	if err != nil {
		return machine.Spec{}, err
	}
	egress, err := mapSlice(s.Policy.Egress, loadRule)
	if err != nil {
		return machine.Spec{}, err
	}
	ingress, err := mapSlice(s.Policy.Ingress, loadRule)
	if err != nil {
		return machine.Spec{}, err
	}
	pod, err := s.Pod.load()
	if err != nil {
		return machine.Spec{}, err
	}
	return machine.Spec{
		Pod:                pod,
		Image:              s.Image,
		Resources:          machine.Resources{VCPUs: s.Resources.VCPUs, MemoryBytes: s.Resources.MemoryBytes},
		Ceiling:            machine.Resources{VCPUs: s.Ceiling.VCPUs, MemoryBytes: s.Ceiling.MemoryBytes},
		RootDiskBytes:      s.RootDiskBytes,
		Disks:              disks,
		Policy:             machine.NetworkPolicy{Egress: egress, Ingress: ingress},
		Kernel:             s.Kernel,
		Command:            s.Command,
		Args:               s.Args,
		Env:                env,
		User:               s.User,
		Files:              files,
		WorkingDir:         s.WorkingDir,
		Probes:             probes,
		OS:                 loadOS(s.OS),
		RoutedPrefixes:     s.RoutedPrefixes,
		RequestedAddresses: s.RequestedAddresses,
		RestartOnBoot:      s.RestartOnBoot,
		Fenced:             s.Fenced,
		Annotations:        s.Annotations,
		HostDirectory:      loadHostDirectory(s.HostDirectory),
		Cgroup:             s.Cgroup,
		Hostname:           s.Hostname,
	}, nil
}

func loadRule(r storedRule) (machine.NetworkRule, error) {
	protocol, err := protocols.decode(r.Protocol)
	if err != nil {
		return machine.NetworkRule{}, err
	}
	ports, _ := mapSlice(r.Ports, infallible(func(p storedPorts) machine.PortRange {
		return machine.PortRange{First: p.First, Last: p.Last}
	}))
	return machine.NetworkRule{Prefix: r.Prefix, Protocol: protocol, Ports: ports}, nil
}

func storeMachine(m *machine.Machine) (*storedMachine, error) {
	if m == nil {
		return nil, nil
	}
	state, err := states.encode(m.State)
	if err != nil {
		return nil, err
	}
	spec, err := storeSpec(m.Spec)
	if err != nil {
		return nil, err
	}
	var end *storedExecRecord
	if m.EntrypointEnd != nil {
		r, err := storeExecRecord(*m.EntrypointEnd)
		if err != nil {
			return nil, err
		}
		end = &r
	}
	containers, err := storeContainers(m.Containers)
	if err != nil {
		return nil, err
	}
	return &storedMachine{
		Images: storeLayers(m.Images), Containers: containers, DeletedLayers: m.DeletedLayers,
		ID: m.ID, State: state, storedSpec: spec,
		RootDisk: m.RootDisk, RootDiskUUID: m.RootDiskUUID,
		User:          storedUser{UID: m.User.UID, GID: m.User.GID},
		Network:       storedNetwork{MAC: m.Network.MAC, Addresses: m.Network.Addresses, Gateways: m.Network.Gateways, Resolvers: m.Network.Resolvers, RoutedPrefixes: m.Network.RoutedPrefixes},
		FailureReason: m.FailureReason, BootMemoryBytes: m.BootMemoryBytes, KernelDigest: m.KernelDigest, VMMVersion: m.VMMVersion, Run: m.Run,
		StartedInBoot: m.StartedInBoot, RestartPending: m.RestartPending, EndPending: m.EndPending,
		FenceLapsedAt:        m.FenceLapsedAt,
		Entrypoint:           storeIDs(m.Entrypoint),
		EntrypointEnd:        end,
		Agent:                storeAgent(m.Agent),
		Layers:               storeLayers(m.Layers),
		SharedMemoryBytes:    m.SharedMemoryBytes,
		SharedMemoryID:       m.SharedMemoryID,
		NestedVirtualization: m.Hardware.NestedVirtualization,
	}, nil
}

// storeLayers is the stored form of the layers, nil for none.
func storeLayers(layers []machine.Layer) []storedLayer {
	var out []storedLayer
	for _, l := range layers {
		out = append(out, storedLayer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	return out
}

// layersOf is what the stored layers are, nil for none.
func layersOf(stored []storedLayer) []machine.Layer {
	var out []machine.Layer
	for _, l := range stored {
		out = append(out, machine.Layer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	return out
}

// storeAgent is the stored form of the agent, nil for none.
func storeAgent(a *machine.GuestAgent) *storedAgent {
	if a == nil {
		return nil
	}
	return &storedAgent{Version: a.Version, Features: a.Features}
}

// agent is what the stored agent is, nil for none.
func (a *storedAgent) agent() *machine.GuestAgent {
	if a == nil {
		return nil
	}
	return &machine.GuestAgent{Version: a.Version, Features: a.Features}
}

// storeTerminal is the stored form of the size, nil for none.
func storeTerminal(t *machine.TerminalSize) *storedTerminal {
	if t == nil {
		return nil
	}
	return &storedTerminal{Rows: t.Rows, Columns: t.Columns}
}

// size is what the stored size is, nil for none.
func (t *storedTerminal) size() *machine.TerminalSize {
	if t == nil {
		return nil
	}
	return &machine.TerminalSize{Rows: t.Rows, Columns: t.Columns}
}

// storeIDs is the stored form of ids, nil for none.
func storeIDs(ids *machine.IDs) *storedUser {
	if ids == nil {
		return nil
	}
	return &storedUser{UID: ids.UID, GID: ids.GID}
}

func (s *storedMachine) load() (*machine.Machine, error) {
	if s == nil {
		return nil, nil
	}
	state, err := states.decode(s.State)
	if err != nil {
		return nil, err
	}
	spec, err := s.storedSpec.load()
	if err != nil {
		return nil, err
	}
	var end *machine.ExecRecord
	if s.EntrypointEnd != nil {
		r, err := s.EntrypointEnd.load()
		if err != nil {
			return nil, err
		}
		end = &r
	}
	// A record written before the ceiling and the boot memory existed holds
	// neither: the Machine had no ceiling above its resources, and booted
	// with its memory (ADR 0029).
	spec.Ceiling = spec.Ceiling.OrElse(spec.Resources)
	if s.BootMemoryBytes == 0 {
		s.BootMemoryBytes = spec.Resources.MemoryBytes
	}
	containers, err := loadContainers(s.Containers)
	if err != nil {
		return nil, err
	}
	return &machine.Machine{
		Images: layersOf(s.Images), Containers: containers, DeletedLayers: s.DeletedLayers,
		BootMemoryBytes: s.BootMemoryBytes,
		ID:              s.ID, State: state, Spec: spec,
		RootDisk: s.RootDisk, RootDiskUUID: s.RootDiskUUID,
		User:          machine.User{UID: s.User.UID, GID: s.User.GID},
		Network:       machine.NetworkIdentity{MAC: s.Network.MAC, Addresses: s.Network.Addresses, Gateways: s.Network.Gateways, Resolvers: s.Network.Resolvers, RoutedPrefixes: s.Network.RoutedPrefixes},
		FailureReason: s.FailureReason,
		KernelDigest:  s.KernelDigest,
		VMMVersion:    s.VMMVersion,
		Run:           s.Run,
		StartedInBoot: s.StartedInBoot, RestartPending: s.RestartPending, EndPending: s.EndPending,
		FenceLapsedAt:     s.FenceLapsedAt,
		Entrypoint:        s.Entrypoint.ids(),
		EntrypointEnd:     end,
		Agent:             s.Agent.agent(),
		Layers:            layersOf(s.Layers),
		SharedMemoryBytes: s.SharedMemoryBytes,
		SharedMemoryID:    s.SharedMemoryID,
		Hardware:          machine.Hardware{NestedVirtualization: s.NestedVirtualization},
	}, nil
}

// ids is what the stored ids are, nil for none.
func (u *storedUser) ids() *machine.IDs {
	if u == nil {
		return nil
	}
	return &machine.IDs{UID: u.UID, GID: u.GID}
}

func storeExec(e machine.ExecEntry) (storedExec, error) {
	record, err := storeExecRecord(e.Record)
	if err != nil {
		return storedExec{}, err
	}
	return storedExec{
		Machine: e.Machine, ID: e.ID, Request: e.Request, Answered: e.Answered,
		Spec:   storedExecSpec{Command: e.Spec.Command, Env: e.Spec.Env, WorkingDir: e.Spec.WorkingDir, User: e.Spec.User, AdditionalGIDs: e.Spec.AdditionalGIDs, Stdin: e.Spec.Stdin, TimeoutSeconds: e.Spec.TimeoutSeconds, Terminal: storeTerminal(e.Spec.Terminal), Container: e.Spec.Container, HoldOutput: e.Spec.HoldOutput, ProcessGroup: e.Spec.ProcessGroup},
		Record: record,
	}, nil
}

func (s storedExec) load() (machine.ExecEntry, error) {
	record, err := s.Record.load()
	if err != nil {
		return machine.ExecEntry{}, err
	}
	return machine.ExecEntry{
		Machine: s.Machine, ID: s.ID, Request: s.Request, Answered: s.Answered,
		Spec:   machine.ExecSpec{Command: s.Spec.Command, Env: s.Spec.Env, WorkingDir: s.Spec.WorkingDir, User: s.Spec.User, AdditionalGIDs: s.Spec.AdditionalGIDs, Stdin: s.Spec.Stdin, TimeoutSeconds: s.Spec.TimeoutSeconds, Terminal: s.Spec.Terminal.size(), Container: s.Spec.Container, HoldOutput: s.Spec.HoldOutput, ProcessGroup: s.Spec.ProcessGroup},
		Record: record,
	}, nil
}

func storeExecRecord(r machine.ExecRecord) (storedExecRecord, error) {
	status, err := execStatuses.encode(r.Status)
	if err != nil {
		return storedExecRecord{}, err
	}
	return storedExecRecord{ID: r.ID, Status: status, Reason: r.Reason, ExitCode: r.ExitCode, TermSignal: r.TermSignal, EndedAt: r.EndedAt, TimedOut: r.TimedOut}, nil
}

func (s storedExecRecord) load() (machine.ExecRecord, error) {
	status, err := execStatuses.decode(s.Status)
	if err != nil {
		return machine.ExecRecord{}, err
	}
	return machine.ExecRecord{ID: s.ID, Status: status, Reason: s.Reason, ExitCode: s.ExitCode, TermSignal: s.TermSignal, EndedAt: s.EndedAt.UTC(), TimedOut: s.TimedOut}, nil
}

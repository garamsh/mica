// Package machine is the inside of the micad daemon: the lifecycle of the
// Machines on one node and the invariants over them. It names no VMM, disk,
// network, registry or wire format; every crossing is a port declared here.
package machine

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"time"
)

// MachineID is the client-chosen identifier of a Machine.
type MachineID string

// RequestID is the client-chosen identifier of one creating call.
type RequestID string

// DiskID identifies a disk the node holds.
type DiskID string

// ImageDigest names an image on the node by its digest, never by a tag.
type ImageDigest string

// DiskOwner names the Machine that owns a disk and the UID and GID of its VMM
// user (ADR 0015).
type DiskOwner struct {
	ID  MachineID
	UID uint32
	GID uint32
	// ProjectQuota formats a root disk with ext4 project quotas, which a
	// Pod-form Machine's volumes and writable layers are bounded by (ADR 0193).
	ProjectQuota bool
}

// UIDRange names a contiguous range of UIDs (and GIDs) the node reserves
// for its Machines (ADR 0015).
type UIDRange struct {
	First uint32
	Count uint32
}

// Validate returns an error if the range is unusable: First is root, Count is
// empty, or the top of the range overflows uint32.
func (r UIDRange) Validate() error {
	switch {
	case r.First == 0:
		return errors.New("UID range must not include root (UID 0)")
	case r.Count == 0:
		return errors.New("UID range must have at least one entry")
	}
	// Check that First+Count-1 does not overflow MaxUint32.
	if r.Count > 0 && r.First > ^uint32(0)-(r.Count-1) {
		return errors.New("UID range overflows uint32")
	}
	return nil
}

// Contains returns true if uid falls within the range [First, First+Count).
// It uses subtraction to avoid the overflow that a direct sum would cause.
func (r UIDRange) Contains(uid uint32) bool {
	return uid >= r.First && uid-r.First < r.Count
}

// User is the UID and GID of a Machine's VMM user, always equal (ADR 0015).
type User struct {
	UID uint32
	GID uint32
}

// State is where a Machine is in its lifecycle.
type State int

const (
	// StateCreated is configured on the node and has no VMM process.
	StateCreated State = iota
	// StateRunning is booted; the guest executes.
	StateRunning
	// StatePaused is stopped with memory held.
	StatePaused
	// StateStopped is not executing; disks are retained.
	StateStopped
	// StateFaulted is a Machine whose state micad cannot establish.
	StateFaulted
)

// String returns the state's name as runtime-api.md spells it.
func (s State) String() string {
	switch s {
	case StateCreated:
		return "Created"
	case StateRunning:
		return "Running"
	case StatePaused:
		return "Paused"
	case StateStopped:
		return "Stopped"
	case StateFaulted:
		return "Faulted"
	default:
		return fmt.Sprintf("State(%d)", int(s))
	}
}

// Resources is an absolute target for a Machine's CPU and memory.
type Resources struct {
	VCPUs       uint32
	MemoryBytes uint64
}

// MemoryAlignment is the unit a memory figure is a multiple of: the step a
// hot-plugged memory device takes. The lifecycle refuses any other figure for a
// Machine's resources or ceiling (ADR 0029).
const MemoryAlignment = 2 << 20

// OrElse returns r with each figure that is zero taken from other.
func (r Resources) OrElse(other Resources) Resources {
	if r.VCPUs == 0 {
		r.VCPUs = other.VCPUs
	}
	if r.MemoryBytes == 0 {
		r.MemoryBytes = other.MemoryBytes
	}
	return r
}

// within reports whether each figure of r is at most that of ceiling.
func (r Resources) within(ceiling Resources) bool {
	return r.VCPUs <= ceiling.VCPUs && r.MemoryBytes <= ceiling.MemoryBytes
}

// DiskAttachment is a disk attached to a Machine and how it is attached.
type DiskAttachment struct {
	Disk     DiskID
	ReadOnly bool
	// MountPath is where the guest mounts the disk's filesystem before the
	// entrypoint runs; empty mounts nothing (ADR 0053).
	MountPath string
}

// Spec is what Create Machine carries, and what a Machine is configured with.
type Spec struct {
	Image     ImageDigest
	Resources Resources
	// Ceiling is the most a live resize of the Machine reaches, and the most
	// the guest can have (ADR 0029). A figure Create is given as zero is the
	// Machine's resources; a Machine holds every figure set, and none below
	// its resources.
	Ceiling Resources
	// Kernel is the name of the node's guest kernel the Machine's next start
	// boots (ADR 0045); KernelDigest is the kernel it runs. Create is given a name or none, and records the name it resolved;
	// a record written before names existed holds none, which Start reads as the
	// node's default.
	Kernel        string
	RootDiskBytes uint64
	Disks         []DiskAttachment
	Policy        NetworkPolicy
	// Command and Args replace the image's entrypoint and command, Env is
	// applied over the image's environment, User replaces the image's user and
	// Files are placed in the guest. Each is empty for a request that set none,
	// and the Machine boots with the image's own. Env values and file content
	// may be secret (ADR 0051). WorkingDir is the directory the entrypoint
	// runs in, empty for the image's (ADR 0052).
	Command    []string
	Args       []string
	Env        []EnvVar
	User       string
	Files      []PlacedFile
	WorkingDir string
	// Probes are the checks of the workload the guest runs from the
	// entrypoint's start (ADR 0057). A start does not change them.
	Probes []Probe
	// OS is set for an OS-form Machine (ADR 0058), which has none of the
	// image-form fields above: no Image, Kernel, RootDiskBytes, Command, Args,
	// Env, User, Files, WorkingDir or Probes.
	OS *OSBoot
	// Pod is set for a Pod-form Machine (ADR 0193), which has none of the
	// image-form fields above and no OS form: its guest runs nothing until a
	// container is created in it.
	Pod *PodSpec
	// RoutedPrefixes are the prefixes the Machine owns besides its addresses
	// (ADR 0061): at most MaxRoutedPrefixes, fixed for its life. The node
	// routes each to the Machine's tap, accepts it as a source from that tap
	// only, and applies the Machine's policy to it as to the Machine's address.
	RoutedPrefixes []netip.Prefix
	// RequestedAddresses are the addresses the client asked the Machine to have,
	// at most one per family (ADR 0069): the node gives the Machine these in
	// place of the ones it would choose, or refuses Create. Fixed for its life.
	RequestedAddresses []netip.Addr
	// RestartOnBoot asks micad to start the Machine again at the first arming of
	// the fencing deadline in a new host boot, when the Machine was Running or
	// being started as the host went down (ADR 0062).
	RestartOnBoot bool
	// Fenced gives the Machine a fence of its own, which the client renews and
	// which ends this Machine's VMM when it lapses (ADR 0064). It is not armed
	// at creation, and the Machine is refused Start until it is.
	Fenced bool
	// Annotations are text the client keeps with the Machine, opaque to micad,
	// written at Create and never changed (ADR 0073). A Machine restored from a
	// snapshot of this one holds the same.
	Annotations map[string]string
	// HostDirectory is the one directory of the host the Machine shares with its
	// guest (ADR 0110). Create records it as the node resolved it; fixed for the
	// Machine's life.
	HostDirectory *HostDirectory
	// Cgroup is the cgroup the client named for the Machine's VMM and its
	// supervisor, in a form CgroupPath reads, as the client gave it; empty
	// keeps the node's own parents. Fixed for the Machine's life.
	Cgroup string
	// Hostname is the hostname a restore gave the guest with a new identity
	// (ADR 0172); empty for a created Machine and for a restore that kept the
	// snapshot's identity. A snapshot carries none.
	Hostname string
}

// Machine is a Machine as Inspect reports it.
type Machine struct {
	ID    MachineID
	State State
	Spec
	// RootDisk is the disk Create Machine made for this Machine.
	RootDisk DiskID
	// RootDiskUUID is the ext4 filesystem UUID of the root disk, sent to
	// the Guest Agent over the channel (ADR 0010).
	RootDiskUUID string
	// BootMemoryBytes is the memory the Machine's VMM booted with, the least a
	// live resize reaches (ADR 0029). It is set at each boot and restore, and is
	// meaningful while the Machine is Running or Paused.
	BootMemoryBytes uint64
	// KernelDigest is the SHA-256 digest, in hex, of the kernel the Machine's
	// running guest was booted with: the one in the boot description of its last
	// start, or the one the snapshot it was restored from recorded. It is empty
	// for a Machine that has never booted, and for a record written before it
	// existed.
	KernelDigest string
	// VMMVersion is the version of the VMM the Machine runs in, the Driver's at
	// its last start or restore, which an upgrade of the daemon leaves running
	// (ADR 0211). In a record it is kept past the VMM's end, and empty for a
	// Machine that has never booted and in one written before it existed.
	// Inspect and List give the VMM of a Running or Paused Machine, and none
	// for any other.
	VMMVersion string
	// Run names the run the VMM is of, drawn at random at each start and
	// restore, so what two calls gave can be told to be of one run. In a
	// record it is kept past the VMM's end, and empty for a Machine that has
	// never booted and in one written before it existed.
	Run string
	// User is the UID and GID allocated for this Machine's VMM (ADR 0015).
	User User
	// Entrypoint is the uid and gid the guest resolved the entrypoint's user
	// to at the Machine's last start, or the one the snapshot it was restored
	// from recorded (ADR 0075). It is nil for a Machine that has never booted,
	// an OS-form Machine, a guest that did not report it, and a record written
	// before it existed.
	Entrypoint *IDs
	// Agent is what the Machine's Guest Agent said of itself at its last start,
	// its version and the features both it and the daemon serve, or what the
	// snapshot it was restored from recorded. It is nil for a Machine that has
	// never booted, an OS-form Machine and a record written before it existed,
	// and a call that needs a feature is refused while it is (ADR 0118 item 12).
	Agent *GuestAgent
	// Layers are the plugin layers the Machine has attached, in the order it
	// attached them (ADR 0180); a Created or Stopped Machine's are plugged at
	// its next start, after its disks.
	Layers []Layer
	// SharedMemoryBytes is the size of the memory the guest shares with the host,
	// zero for none. A start and a restore give the guest new memory of the size.
	SharedMemoryBytes uint64
	// SharedMemoryID names the memory made last, drawn at random each time some
	// is made: a detach and an attach give one run another. In a record it is
	// kept past the memory's end.
	SharedMemoryID string
	// Images are the images a Pod-form Machine has attached, read-only: those
	// of its image volumes and of its containers, once each. Like Layers, a
	// Created or Stopped Machine's are plugged at its next start, and the
	// snapshot of the Machine records them (ADR 0193).
	Images []Layer
	// Containers are the containers of a Pod-form Machine, ordered by name, in
	// every state.
	Containers []Container
	// DeletedLayers are the names of containers deleted while the Machine was not
	// running, whose writable layers the root disk still holds. The guest removes
	// them at the Machine's next boot, before any container is made.
	DeletedLayers []string
	// Hardware is what the Machine's last start that named one gave it, kept
	// for its later starts (ADR 0180 item 7).
	Hardware Hardware
	// Network is the identity micad assigned for the Machine's life.
	Network NetworkIdentity
	// FailureReason is the reason for the last failure, empty if none.
	FailureReason string
	// StartedInBoot is the host boot a Machine with RestartOnBoot began its
	// last start in. It is empty while the Machine is not running or being
	// started: every commit of a state other than Running and Paused clears it,
	// so a Stop, a failed start and a VMM that ended in its boot leave none
	// (ADR 0062).
	StartedInBoot string
	// RestartPending is set by Restore on a Machine with RestartOnBoot whose
	// VMM ended because the host's boot changed, and cleared by the next start
	// of it and by a Stop (ADR 0062).
	RestartPending bool
	// EndPending is set on a Faulted Machine whose VMM was told to end and did
	// not in time: Watch ends it later (ADR 0226). Every other state clears it.
	EndPending bool
	// FenceLapsedAt is when the Machine's own fence lapsed and ended its VMM,
	// zero if it did not. A start clears it (ADR 0064).
	FenceLapsedAt time.Time
	// EntrypointEnd is the entrypoint's end as the console log gave it when the
	// Machine's VMM last ended with no call asking it to; nil when it has not
	// since the last start, or the log said nothing of the entrypoint. A start
	// clears it.
	EntrypointEnd *ExecRecord
	// Driver is the Driver in service, set by Inspect.
	Driver DriverInfo
	// ProbeResults is one result for each of the Probes, in order, set by
	// Inspect and List and never recorded: the results are held in memory.
	ProbeResults []ProbeResult
}

// Request is the record of a creating call, kept for its repeat.
type Request struct {
	ID RequestID
	// Snapshot is the snapshot a restoring call named, empty for Create. A
	// restoring call's Spec holds only its network policy: the rest of the
	// Machine comes from the snapshot.
	Snapshot SnapshotID
	Spec     Spec
	// Claims are the paths a restoring call gave the snapshot's claim volumes.
	Claims []ClaimPath
	// Failure is the original outcome when the call failed, nil on success.
	Failure *Error
	// FailedAt is when a failure that left no Machine was recorded, which
	// orders the failed attempts the node forgets first (ADR 0164). It is zero
	// on success and on a record written before it was kept.
	FailedAt time.Time
	// Interrupted is set on the record of a restore while it runs, and after one
	// that failed and could not remove its root disk, so that
	// settleInterrupted knows the root disk is that restore's to remove.
	Interrupted bool
	// Restoring is, on the record of a restore while it runs, the Machine it
	// makes, whose network, UID and disks a VMM it leaves goes on to use. It is
	// nil on a record written before it was kept.
	Restoring *Machine
}

// Record is micad's durable record of one identifier: the Machine, if one
// exists, and the creating call that named it.
type Record struct {
	ID      MachineID
	Machine *Machine
	Request Request
	// Execs are the Machine's exec entries: those a Save writes with the
	// record, and all of them in what Load returns.
	Execs []ExecEntry
	// Unreadable is set by StateStore.Load on a record it could not decode, to
	// the reason. Nothing else of such a record is known.
	Unreadable string
}

// The outcome kinds of runtime-api.md §Calling rules. Success is a nil error.
var (
	ErrInvalid            = errors.New("rejected as invalid")
	ErrNotFound           = errors.New("not found")
	ErrConflict           = errors.New("conflict")
	ErrPreconditionFailed = errors.New("precondition failed")
	ErrUnsupported        = errors.New("unsupported")
	ErrExhausted          = errors.New("exhausted")
	ErrFailed             = errors.New("failed")
)

// Error is a call's non-success outcome: its kind and the reason for it.
// errors.Is reaches the kind; errors.As reaches the reason.
type Error struct {
	Kind   error
	Reason string
	// StaleVolume is the claim volume whose disk is not the one a refused
	// restore's snapshot was made with; empty for any other outcome.
	StaleVolume string
}

func (e *Error) Error() string { return e.Kind.Error() + ": " + e.Reason }

// Unwrap returns the outcome kind.
func (e *Error) Unwrap() error { return e.Kind }

// NewError returns an outcome of the kind with its reason, for the other
// domains of the inside that answer calls in these terms.
func NewError(kind error, format string, args ...any) *Error {
	return fail(kind, format, args...)
}

func fail(kind error, format string, args ...any) *Error {
	return &Error{Kind: kind, Reason: fmt.Sprintf(format, args...)}
}

func (m Machine) clone() Machine {
	m.Spec = m.Spec.clone()
	m.Network.Addresses = slices.Clone(m.Network.Addresses)
	m.Network.Gateways = slices.Clone(m.Network.Gateways)
	m.Network.Resolvers = slices.Clone(m.Network.Resolvers)
	m.Network.RoutedPrefixes = slices.Clone(m.Network.RoutedPrefixes)
	if m.Entrypoint != nil {
		entrypoint := *m.Entrypoint
		m.Entrypoint = &entrypoint
	}
	m.Agent = m.Agent.clone()
	m.Layers = slices.Clone(m.Layers)
	m.Images = slices.Clone(m.Images)
	m.Containers = cloneContainers(m.Containers)
	m.DeletedLayers = slices.Clone(m.DeletedLayers)
	if m.EntrypointEnd != nil {
		end := *m.EntrypointEnd
		m.EntrypointEnd = &end
	}
	return m
}

// clone is a copy of the agent that shares nothing with it, nil for nil.
func (a *GuestAgent) clone() *GuestAgent {
	if a == nil {
		return nil
	}
	return &GuestAgent{Version: a.Version, Features: slices.Clone(a.Features)}
}

func (s Spec) clone() Spec {
	s.Disks = slices.Clone(s.Disks)
	s.Policy = s.Policy.clone()
	s.Command = cloneNonEmpty(s.Command)
	s.Args = cloneNonEmpty(s.Args)
	s.Env = cloneNonEmpty(s.Env)
	s.Files = cloneFiles(s.Files)
	s.Probes = cloneProbes(s.Probes)
	s.RoutedPrefixes = cloneNonEmpty(s.RoutedPrefixes)
	s.RequestedAddresses = cloneNonEmpty(s.RequestedAddresses)
	s.Annotations = cloneAnnotations(s.Annotations)
	if s.OS != nil {
		os := *s.OS
		s.OS = &os
	}
	s.Pod = s.Pod.clone()
	if s.HostDirectory != nil {
		d := *s.HostDirectory
		s.HostDirectory = &d
	}
	return s
}

func (s Spec) equal(o Spec) bool {
	return reflect.DeepEqual(s.clone(), o.clone())
}

func (m Machine) attachment(disk DiskID) (DiskAttachment, bool) {
	for _, a := range m.Disks {
		if a.Disk == disk {
			return a, true
		}
	}
	return DiskAttachment{}, false
}

// Hardware is what a start gives a Machine beyond its resources (ADR 0180
// item 7).
type Hardware struct {
	NestedVirtualization bool
}

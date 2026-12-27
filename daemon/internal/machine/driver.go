package machine

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"time"
)

// ErrConsoleUnavailable is a console, or the log of one, that a Driver cannot
// open.
var ErrConsoleUnavailable = errors.New("the console is not available")

// ErrVMMEnded is a VMM that has ended, so the guest port it would have
// answered on no longer exists.
var ErrVMMEnded = errors.New("the VMM has ended")

// GuestAgentPort is the port the Guest Agent listens on in every guest
// (guest.md), the one a caller of Driver.GuestConn names for it.
const GuestAgentPort uint32 = 1024

// Capability is an optional operation a Driver may support.
type Capability string

const (
	// CapabilityDiskHotplug attaches and detaches disks of a Running or
	// Paused Machine.
	CapabilityDiskHotplug Capability = "disk-hotplug"
	// CapabilityCPUResize changes the vCPUs of a Running or Paused Machine.
	CapabilityCPUResize Capability = "cpu-resize"
	// CapabilityMemoryResize changes the memory of a Running or Paused
	// Machine.
	CapabilityMemoryResize Capability = "memory-resize"
	// CapabilityConsole opens sessions to the console of a Running or Paused
	// Machine. The console log is not part of it.
	CapabilityConsole Capability = "console"
	// CapabilityDiskResize grows the drive of a disk a Running Machine holds,
	// so the guest sees the new device size without a restart (ADR 0055).
	CapabilityDiskResize Capability = "disk-resize"
	// CapabilitySnapshot snapshots a Running or Paused Machine and restores
	// a Machine from a snapshot.
	CapabilitySnapshot Capability = "snapshot"
	// CapabilityHostDirectory gives a Machine one directory of the host through
	// virtio-fs (ADR 0110).
	CapabilityHostDirectory Capability = "host-directory"
	// CapabilitySharedMemory is the node's more than the Driver's, which all have
	// it: a node whose configuration has a shared_memory section reports it.
	CapabilitySharedMemory Capability = "shared-memory"
	// CapabilityNestedVirtualization gives a Machine's guest nested
	// virtualization when a start asks for it (ADR 0180 item 7).
	CapabilityNestedVirtualization Capability = "nested-virtualization"
)

// DriverInfo names the Driver in service and what it supports.
type DriverInfo struct {
	Name    string
	Version string
	// UnrecordedVersion is the version of the VMM a Running Machine has whose
	// record was written before Machine.VMMVersion existed.
	UnrecordedVersion string
	// Restores are the other versions of the VMM the Driver restores a
	// snapshot of, each with the VMM of that version (ADR 0234).
	Restores []string
	// CPUModel is the host CPU model the Driver's VMM runs guests on, which a
	// snapshot is only restored on again.
	CPUModel     string
	Capabilities []Capability
	// Limits is the most of a Machine the Driver accepts. The Driver enforces
	// the same figures in Describe.
	Limits DriverLimits
	// IndexedState names the state files a restore of this Driver reads chunk
	// by chunk from the store, which DescribeRestore is then given as their
	// StateIndex (ADR 0177).
	IndexedState []string
	// SharedMemoryFrom is the lowest version of the Driver's VMM that a Machine
	// is given shared memory in; empty for any.
	SharedMemoryFrom string
	// GuestAgentDigest is the hex SHA-256 of the Guest Agent initrd the Driver
	// boots every Machine with, which a client keys a template snapshot by
	// (ADR 0184); empty for a Driver that pins none.
	GuestAgentDigest string
}

// DriverLimits are the upper bounds a Driver enforces on a Machine's
// resources and ceiling. A zero figure states no bound.
type DriverLimits struct {
	MaxVCPUs uint32
	// MaxCommandLine is the longest kernel command line a client may give an
	// OS-form Machine: what the guest kernel takes less the Driver's own
	// parameters and the space before the client's line (ADR 0066).
	MaxCommandLine uint32
}

// DriverSnapshot is what a Driver made of a paused Machine: the files it
// wrote in the run directory. It is the Driver's own and the inside does not
// read the files.
type DriverSnapshot struct {
	Files []string
}

// BlockDevice is a raw disk file handed to a VMM.
type BlockDevice struct {
	Disk     DiskID
	Path     string
	ReadOnly bool
}

// DriveState is whether a running VMM has a drive for a disk, and how it came
// by it.
type DriveState int

const (
	// DriveAbsent is a disk the VMM has no drive for.
	DriveAbsent DriveState = iota
	// DriveAtBoot is a drive the VMM was started with, so the guest has it
	// from its own boot and was never asked to find it.
	DriveAtBoot
	// DriveHotPlugged is a drive added to the running VMM, which the guest
	// finds when it is asked (ADR 0022).
	DriveHotPlugged
)

// NetworkDevice is a tap's name and the guest MAC; the Driver learns no
// address and no policy.
type NetworkDevice struct {
	Tap string
	MAC string
}

// BootSpec is what a Driver needs from the lifecycle to boot a Machine.
// Devices are in boot order: the image, then the root disk, then the disks of
// the claim volumes.
type BootSpec struct {
	Devices []BlockDevice
	// RecordedDisks are the disks a restored snapshot recorded, which its saved
	// state already holds (ADR 0041). A Driver does not bind them as devices:
	// it lists each as a run file for the supervisor to link (ADR 0042). A boot
	// has none; it hot-plugs its disks.
	RecordedDisks []BlockDevice
	Network       NetworkDevice
	// Kernel is the guest kernel of a boot; a restore carries none, since a
	// restored guest is already running one (ADR 0045).
	Kernel KernelFile
	// Initrd and CommandLine are set only for an OS-form Machine (ADR 0058):
	// the boot set's initrd, and the line the client adds to the parameters the
	// Driver puts first. An image-form boot sets neither and a Driver boots its
	// own initrd and line.
	Initrd      KernelFile
	CommandLine string
	Resources   Resources
	// Ceiling is the most the guest can have (ADR 0029). A figure left zero is
	// the figure of Resources.
	Ceiling Resources
	// VMMVersion is the version of the VMM a restore runs, the one that made
	// the snapshot: the Driver's Version or one of its Restores. A boot has
	// none and runs the Driver's Version.
	VMMVersion string
	// RunDir is the Machine's run directory on the host, where micad connects to
	// the VMM's API socket and vsock socket by path (ADR 0015); the VMM names
	// them under InRunDir. The Supervision port names it and the supervisor is
	// given the same.
	RunDir string
	// HostDirectory is the Machine's host directory as the node resolved it, nil
	// for a Machine with none; the lifecycle sets it, and a Driver that reports
	// CapabilityHostDirectory gives the VMM a virtio-fs device for it, whose
	// socket is InRunDir/HostDirectorySocket (ADR 0110).
	HostDirectory *HostDirectory
	// Virtiofsd is the host path of the virtiofsd that serves HostDirectory.
	Virtiofsd string
	// HostDirectoryRoot is the root the node allows host directories below, which
	// the supervisor opens HostDirectory beneath (ADR 0110 item 4).
	HostDirectoryRoot string
	// Cgroup is the cgroup the Machine was created or restored with, empty for
	// none: the supervisor and the VMM run below the path CgroupPath gives for
	// it.
	Cgroup string
	// Hardware is what the Machine's starts give it beyond its resources; a
	// Driver gives only what its capabilities report.
	Hardware Hardware
	// NewIdentity is set for a restore that gives the guest a new identity,
	// the way a Machine is made from a template's snapshot (ADR 0118 item 2):
	// a Driver that serves memory lazily records the pages such a guest
	// touches when its snapshot carries no page list (ADR 0181).
	NewIdentity bool
	// SharedDir is the host directory the Machine's shared memory is put in,
	// which its VMM sees at InSharedDir; empty where the node has none.
	SharedDir string
}

// HostDirectorySocket is the name in the run directory of the socket of the
// virtiofsd of a Machine's host directory (ADR 0110).
const HostDirectorySocket = "virtiofsd.sock"

// PageServerSocket is the name in the run directory of the socket the page
// server of a restore listens on for the VMM's userfaultfd (ADR 0177).
const PageServerSocket = "memory.sock"

// The page list of a restore served through userfaultfd: the order its guest
// first touched the pages of its memory file (ADR 0181). Each name is a file
// in the run directory beside PageServerSocket.
const (
	// PrefetchPages is the page list the snapshot carries, which the page
	// server resolves ahead of the guest.
	PrefetchPages = "memory.pages"
	// RecordPages, present when the snapshot carries no list, has the page
	// server record the guest's first touches at TouchedPages.
	RecordPages = "memory.record"
	// TouchedPages is the page list the page server records.
	TouchedPages = "memory.touched"
)

// OSForm reports whether the boot is an OS-form Machine's, which names its own
// initrd (ADR 0058).
func (b BootSpec) OSForm() bool { return b.Initrd.Path != "" }

// MaxKernelCommandLine is the longest kernel command line a guest takes:
// COMMAND_LINE_SIZE is 2048 on x86_64 and counts the terminating NUL.
const MaxKernelCommandLine = 2047

// OSCommandLine is the line an OS-form boot gives the guest: the Driver's
// parameters, then the client's line, which wins where the kernel takes the
// last of a repeated parameter (ADR 0059).
func OSCommandLine(params, client string) string {
	if client == "" {
		return params
	}
	return params + " " + client
}

// MaxClientCommandLine is the longest client line that OSCommandLine joins to
// the Driver's parameters within MaxKernelCommandLine.
func MaxClientCommandLine(params string) uint32 {
	return uint32(max(MaxKernelCommandLine-len(params)-1, 0))
}

// The paths a VMM sees its Machine's files at, inside its root (ADR 0019).
// They are the same for every Machine, so nothing a VMM records of a Machine
// names a host path, and a Machine restored from that record has its own files
// bound to the same paths. A Driver describes devices to its VMM by these paths
// only.
const (
	// InKernel and InInitrd are the guest kernel and the initrd.
	InKernel = "/boot/kernel"
	InInitrd = "/boot/initrd"
	// InRunDir is the Machine's run directory, where the VMM creates its API
	// socket and its vsock socket.
	InRunDir = "/run"
	// InSnapshotDir is the directory of a restored VMM's root where the files
	// of the snapshot are bound, read-only. A Driver names its own files under
	// it, as it names its sockets under InRunDir.
	InSnapshotDir = "/snapshot"
	// InSharedDir is the directory micad puts the memory the guest shares with
	// the host in, under SharedMemoryFile, while the VMM runs. The VMM can open
	// the file and can add none.
	InSharedDir = "/shared"
)

// SharedMemoryFile is the name of a Machine's shared memory in its SharedDir.
const SharedMemoryFile = "memory"

// SharedMemoryOffset is where the shared bytes begin in the file. The guest's
// kernel keeps its own header of the device before it.
const SharedMemoryOffset = 2 << 20

// InDisk is the path of the block device at a position of BootSpec.Devices.
// For a Machine the positions are its image (0), its root disk (1) and its
// attached disks in the order they were attached; a converter has its output
// disk at 0. A Driver learns no more of what a device holds (ADR 0010).
func InDisk(position int) string { return "/disk/" + strconv.Itoa(position) }

// File is a host file made visible to the VMM at a path in its root.
type File struct {
	// Host is the file's path on the host, which the supervisor opens.
	Host string
	// In is the file's path in the VMM's root: one of the names above.
	In       string
	ReadOnly bool
	// SHA256 is the file's digest in hex, or empty for a file that is not
	// pinned. The supervisor checks it against the file it opens and mounts
	// that file, so the file checked is the file the VMM is given (ADR 0019).
	SHA256 string
	// FixedSize keeps the VMM from cutting the file, or each file of a
	// directory, shorter, or from opening one truncated; it can still write.
	FixedSize bool
}

// DeviceFiles are the devices of a boot description as files at their fixed
// paths, in boot order.
func DeviceFiles(devices []BlockDevice) []File {
	files := make([]File, 0, len(devices))
	for i, dev := range devices {
		files = append(files, File{Host: dev.Path, In: InDisk(i), ReadOnly: dev.ReadOnly})
	}
	return files
}

// PipeTrigger is a pipe the supervisor creates and passes the write end of to
// the VMM as descriptor FD, and the bytes it ends the VMM on when it finds them
// in what the VMM writes. The zero value, with no Match, is no pipe.
type PipeTrigger struct {
	FD    int
	Match []byte
}

// ProcessDescription is the VMM process a Driver describes for the
// supervisor to start and confine. It grants no capability, chooses no user
// and skips no step (ADR 0015).
type ProcessDescription struct {
	// Executable is a host path, and is at the same path in the VMM's root.
	Executable string
	// ExecutableSHA256 is its digest in hex, or empty when it is not pinned;
	// it is checked as File.SHA256 is.
	ExecutableSHA256 string
	Args             []string
	// BootFiles are the files of the boot description, with their modes: at
	// the fixed paths above.
	BootFiles []File
	// ReadFiles are host files the VMM reads beyond the boot files.
	ReadFiles []string
	// RunFiles are host files the supervisor hard links into the run directory,
	// each under its Name, after it creates the directory and before it starts
	// the VMM (ADR 0042). A name or path it refuses, or a link it cannot make,
	// fails the start.
	RunFiles []RunFile
	// DeviceNodes are the device nodes the VMM opens.
	DeviceNodes []string
	// TapByDescriptor is true when the VMM takes its tap by descriptor.
	TapByDescriptor bool
	// EndOn is a pipe the supervisor ends the VMM on (ADR 0026), for a VMM that
	// outlives a guest reset. The zero value is no pipe.
	EndOn    PipeTrigger
	Overhead ProcessOverhead

	// Tap, Guest and RunDir are the lifecycle's, never the Driver's: For overwrites
	// them from the Machine, so a Driver cannot misstate what the cgroup's
	// limits are computed from.
	//
	// Tap is the Machine's tap, empty for a VMM with no network device. The
	// supervisor opens it and passes it as descriptor 3 when TapByDescriptor is
	// set; a VMM that opens it by name shares the host's network namespace, and
	// every other VMM gets one of its own.
	Tap string
	// Guest is the most memory and vCPUs the guest can have, its ceiling
	// (ADR 0029), which with Overhead fix the VMM's cgroup limits.
	Guest Resources
	// RunDir is the Machine's run directory on the host, the one its BootSpec
	// names. The supervisor bind-mounts it read-write at InRunDir in the VMM's
	// root.
	RunDir string
	// HostDirectory and Virtiofsd are the boot's: the supervisor starts a virtiofsd
	// of Virtiofsd for the directory before the VMM, listening at
	// RunDir/HostDirectorySocket (ADR 0110).
	HostDirectory *HostDirectory
	Virtiofsd     string
	// HostDirectoryRoot is the root HostDirectory lies strictly below, which the
	// supervisor opens it beneath.
	HostDirectoryRoot string
	// Cgroup is the boot's: the cgroup, in a form CgroupPath reads, the
	// supervisor and the VMM run below in place of the node's own parents.
	Cgroup string
	// PageServer is the Driver's, for a restore whose guest memory is served
	// through userfaultfd; nil for any other start.
	PageServer *PageServer
	// HeldFiles are the lifecycle's, never the Driver's: open files the
	// supervisor and the VMM keep open as long as they run, so the locks on them
	// outlive micad (ADR 0221).
	HeldFiles []*os.File
}

// PageServer is what the supervisor starts before the VMM, confined as the VMM
// is, to serve the guest's memory from a snapshot's chunks as the guest touches
// it, listening at RunDir/PageServerSocket (ADR 0177).
type PageServer struct {
	// Index is the host path of the memory file's StateIndex.
	Index string
	// Chunks are the host paths of the chunks Index names, each a file named by
	// its SHA-256 in hex.
	Chunks []string
	// Limits are what the page server may use, in a cgroup of its own: the
	// whole of each figure, with nothing of the guest's added (ADR 0226).
	Limits ProcessOverhead
}

// RunFile is a host file the supervisor hard links into the Machine's run
// directory before it starts the VMM (ADR 0042).
type RunFile struct {
	// Name is the link's name in the run directory: one file name.
	Name string
	// Path is the host file's absolute path.
	Path string
}

// For returns the description with the parts of it that come from the
// Machine's boot rather than from the Driver (ADR 0015).
func (p ProcessDescription) For(boot BootSpec) ProcessDescription {
	p.Tap, p.Guest, p.RunDir = boot.Network.Tap, boot.Ceiling.OrElse(boot.Resources), boot.RunDir
	p.HostDirectory, p.Virtiofsd, p.HostDirectoryRoot = boot.HostDirectory, boot.Virtiofsd, boot.HostDirectoryRoot
	p.Cgroup = boot.Cgroup
	if boot.SharedDir != "" {
		p.BootFiles = append(slices.Clip(p.BootFiles), File{Host: boot.SharedDir, In: InSharedDir, FixedSize: true})
	}
	return p
}

// ProcessOverhead is what the VMM's cgroup limits are set from (ADR 0015).
// MemoryBytes and CPUs are added to the guest's memory and vCPUs. Tasks is not:
// it is the whole task count for this Machine's vCPUs and devices, which the
// Driver computes from the BootSpec and which becomes pids.max as it is.
type ProcessOverhead struct {
	MemoryBytes uint64
	Tasks       uint32
	CPUs        float64
}

// Driver is the conversation with a virtual machine monitor. It describes the
// VMM process and drives the VMM once the supervisor has started it; it never
// starts the process itself.
//
// An operation that needs a Capability the Driver does not report returns an
// error wrapping ErrUnsupported. The operations are Console (CapabilityConsole),
// AttachDisk, DetachDisk and Drive (CapabilityDiskHotplug), ResizeDisk
// (CapabilityDiskResize), Resize
// (CapabilityCPUResize for the vCPUs, CapabilityMemoryResize for the memory),
// and Snapshot, DescribeRestore and Restore
// (CapabilitySnapshot).
type Driver interface {
	// Info names the Driver and the optional operations it supports.
	Info() DriverInfo
	// Describe states the VMM process for a Machine's start.
	Describe(ctx context.Context, id MachineID, spec BootSpec) (ProcessDescription, error)
	// Boot configures the started VMM and boots the guest, from the boot
	// description Describe was given: the lifecycle holds it and passes it again,
	// so a Driver keeps nothing between the two, and reads nothing back from a
	// directory the VMM's user can write.
	Boot(ctx context.Context, id MachineID, spec BootSpec) error
	// GuestConn opens a new byte stream to the guest's port of the Machine and
	// returns it, ready for the Guest Agent's protocol: whatever the VMM needs
	// before the first byte reaches the guest (a connect request to its vsock
	// socket in the run directory, for one) is the Driver's, and is finished
	// before this returns. The caller closes the stream and opens another
	// after a break. A Machine whose VMM has ended is ErrVMMEnded joined
	// with ErrGuestUnreachable; a guest that refuses the port is
	// ErrGuestUnreachable.
	GuestConn(ctx context.Context, id MachineID, port uint32) (net.Conn, error)
	// Console opens a new session to the console of the Machine and returns it:
	// what the guest writes to its console is read from it, and what is written
	// to it reaches the guest's console as input. Each call opens its own
	// session, and sessions do not affect one another or the Machine. The
	// caller closes the session; a session also ends when the Machine's VMM
	// does, reading to io.EOF. A Machine whose VMM is not running is
	// ErrConsoleUnavailable.
	Console(ctx context.Context, id MachineID) (io.ReadWriteCloser, error)
	// ConsoleLog returns what the Machine's console has written, from the
	// start of its run, up to the moment of the call. After the Machine's VMM
	// has ended, it is all the console ever wrote: establishing that nothing is
	// still on its way to the log is the Driver's. A Machine with no log is
	// ErrConsoleUnavailable.
	ConsoleLog(ctx context.Context, id MachineID) (io.ReadCloser, error)
	// Shutdown asks the guest to stop and waits up to grace for it to do so.
	Shutdown(ctx context.Context, id MachineID, grace time.Duration) error
	Pause(ctx context.Context, id MachineID) error
	Resume(ctx context.Context, id MachineID) error
	// AttachDisk, DetachDisk and Drive need CapabilityDiskHotplug.
	AttachDisk(ctx context.Context, id MachineID, dev BlockDevice) error
	DetachDisk(ctx context.Context, id MachineID, disk DiskID) error
	// Drive reports whether the running VMM of the Machine has a drive for the
	// disk and how it came by it (ADR 0023). It reads the VMM and changes
	// nothing.
	Drive(ctx context.Context, id MachineID, disk DiskID) (DriveState, error)
	// ResizeDisk needs CapabilityDiskResize. It grows the drive of a disk the
	// running VMM of the Machine has to sizeBytes, the size the disk's file now
	// has, and returns when the VMM has taken the change and told the guest. It
	// never changes the host file. Repeating it for a size the drive has is
	// safe.
	ResizeDisk(ctx context.Context, id MachineID, disk DiskID, sizeBytes uint64) error
	// Resize needs the capability of each resource the target changes.
	Resize(ctx context.Context, id MachineID, target Resources) error
	// AttachSharedMemory has the running VMM map the file at SharedMemoryFile of
	// the Machine's SharedDir as a device of its guest, and DetachSharedMemory
	// has it let go, once the guest has released the device. A restore of a
	// snapshot whose Machine had it opens the file at the same path, so a new one
	// of the same size is there before the VMM starts.
	AttachSharedMemory(ctx context.Context, id MachineID) error
	DetachSharedMemory(ctx context.Context, id MachineID) error
	// HasSharedMemory reads the VMM and changes nothing. It answers true until the
	// VMM has let the file go, so also while a detach waits for the guest.
	HasSharedMemory(ctx context.Context, id MachineID) (bool, error)
	// Snapshot, DescribeRestore and Restore need CapabilitySnapshot.
	//
	// Snapshot writes the paused Machine's memory and device state to files
	// in its run directory, under the same names on every Snapshot of a
	// Machine, so the files a failed attempt left are written over by the next.
	Snapshot(ctx context.Context, id MachineID) (DriverSnapshot, error)
	// DescribeRestore is Describe for a Machine that boots from the files of a
	// snapshot. The boot's network device is the new Machine's tap, not the one
	// the snapshot recorded. Its boot files are exactly those its VMM opens on
	// restore, at their fixed paths and none other (ADR 0027).
	DescribeRestore(ctx context.Context, id MachineID, spec BootSpec, files []string) (ProcessDescription, error)
	// Restore sees the snapshot loaded into the started VMM, which a VMM that
	// restores from its command line does as it starts, and leaves the VM
	// paused: Resume runs it. It is given the boot description DescribeRestore was, as Boot
	// is, so the Driver keeps nothing between the two calls.
	Restore(ctx context.Context, id MachineID, spec BootSpec) error
	// Observe sets the function the Driver calls for each event it raises on
	// its own, from any goroutine. NewService calls it once.
	Observe(report func(DriverEvent))
}

func (i DriverInfo) has(c Capability) bool {
	return slices.Contains(i.Capabilities, c)
}

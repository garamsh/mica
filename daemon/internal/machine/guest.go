package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"slices"
	"time"
)

// ExecID is the client-chosen identifier of an exec record.
type ExecID string

// ExecSpec is the command an exec starts.
type ExecSpec struct {
	Command    []string
	Env        map[string]string
	WorkingDir string
	// User is the OCI-form user an exec runs as; empty is the entrypoint's.
	// The entrypoint's own spec does not set it: Boot carries that user apart.
	User string
	// AdditionalGIDs are the command's supplementary groups beside those its
	// user's name brings; with no User and none, it has the entrypoint's.
	AdditionalGIDs []uint32
	// Stdin gives the command an input WriteExecInput writes to, in place of
	// an empty one.
	Stdin bool
	// TimeoutSeconds, when non-zero, has the guest end the command with SIGKILL
	// that many seconds after it started.
	TimeoutSeconds uint32
	// Terminal, when set, runs the command on a new pseudo-terminal of this
	// size in place of pipes: its output is OutputStdout alone and its input is
	// written with WriteExecInput, whatever Stdin says. It needs a guest whose
	// agent serves FeatureTerminal.
	Terminal *TerminalSize
	// Container is the container of a Pod-form Machine whose root the command
	// runs in; empty is the guest's own root.
	Container string
	// HoldOutput has the command wait while the output its client has not taken
	// fills what the guest keeps (OutputRead). A guest whose agent does not serve
	// FeatureHoldOutput runs it without waiting.
	HoldOutput bool
	// ProcessGroup runs the command in a process group of its own, which
	// Signal then signals as a whole. It needs a guest whose agent serves
	// FeatureProcessGroup.
	ProcessGroup bool
}

// TerminalSize is a terminal's window size in character cells, each 1 to
// MaxTerminalCells.
type TerminalSize struct {
	Rows    uint32
	Columns uint32
}

// MaxTerminalCells is the most rows or columns a terminal has: the kernel's
// window size holds each in 16 bits.
const MaxTerminalCells = math.MaxUint16

// check refuses a size with a dimension of zero or above MaxTerminalCells.
func (t TerminalSize) check() error {
	if t.Rows < 1 || t.Rows > MaxTerminalCells || t.Columns < 1 || t.Columns > MaxTerminalCells {
		return fail(ErrInvalid, "the terminal size %dx%d is not 1 to %d rows and columns", t.Rows, t.Columns, MaxTerminalCells)
	}
	return nil
}

// FeatureTerminal is the Guest Agent's feature of a terminal exec and its
// resize (guest.md §Hello). An agent that does not serve it ignores
// ExecSpec.Terminal and runs the command on pipes, so a terminal is asked
// only of a guest that named it at its boot.
const FeatureTerminal = "terminal/v1"

// FeatureRemoveFile is the Guest Agent's feature of RemoveFile (guest.md
// §Hello). An agent that does not serve it refuses the call as one it does
// not know, so a removal is asked only of a guest that named it at its boot.
const FeatureRemoveFile = "remove-file/v1"

// FeatureHoldOutput is the Guest Agent's feature of ExecSpec.HoldOutput
// (guest.md §Hello).
const FeatureHoldOutput = "hold-output/v1"

// FeatureSharedMemory is the Guest Agent's feature of FindSharedMemory and
// ReleaseSharedMemory (guest.md §Hello).
const FeatureSharedMemory = "shared-memory/v1"

// FeatureProcessGroup is the Guest Agent's feature of ExecSpec.ProcessGroup
// (guest.md §Hello). An agent that does not serve it ignores the field and
// signals the command's first process alone, so it is asked only of a guest
// that named it at its boot.
const FeatureProcessGroup = "process-group/v1"

// FeatureDrivers is the Guest Agent's feature of what a device's driver needs:
// PluginService.Restart, and the shared memory at one path (guest.md §Hello).
const FeatureDrivers = "drivers/v1"

// FeatureWholeRead is the Guest Agent's feature of a ReadFile that ends as
// ErrFileChanged when the file changed (guest.md §Hello). An agent that does not
// serve it ends the read cleanly whatever changed.
const FeatureWholeRead = "whole-read/v1"

// GuestAgent is what a Machine's Guest Agent said of itself at the Machine's
// boot: its version, and the features both it and the daemon serve.
type GuestAgent struct {
	Version  string
	Features []string
}

// Serves reports whether the agent named the feature.
func (a *GuestAgent) Serves(feature string) bool {
	return a != nil && slices.Contains(a.Features, feature)
}

// GuestBooted is what a guest answered to Boot.
type GuestBooted struct {
	// Entrypoint is the uid and gid the guest resolved the entrypoint's user
	// to, nil when the guest did not report them.
	Entrypoint *IDs
	// Agent is what the agent said of itself before the boot.
	Agent GuestAgent
}

// ExecStatus is where an exec record is.
type ExecStatus int

const (
	// ExecNotStarted is a command that did not start; Reason says why.
	ExecNotStarted ExecStatus = iota
	// ExecStarted is a command that runs, as far as micad knows.
	ExecStarted
	// ExecExited is a command that ended; ExitCode or TermSignal says how.
	ExecExited
	// ExecCutShort is a command whose Machine stopped while it ran.
	ExecCutShort
)

// ExecRecord is what micad knows of one command.
type ExecRecord struct {
	ID     ExecID
	Status ExecStatus
	// Reason is why the command did not start or was cut short.
	Reason string
	// ExitCode is the exit code of an exited command that was not killed by a
	// signal.
	ExitCode int32
	// TermSignal is the signal that ended an exited command, or zero.
	TermSignal int32
	// EndedAt is when an exited command ended by the guest's clock, as the
	// Guest Agent read it when it reaped the command. It is zero where the
	// guest gave no time; micad never puts its own in its place.
	EndedAt time.Time
	// TimedOut is a command the guest ended with SIGKILL at its
	// ExecSpec.TimeoutSeconds.
	TimedOut bool
}

// ExecInput is how much of a command's input the guest has taken.
type ExecInput struct {
	// Accepted is the length of the input the command's pipe has taken.
	Accepted uint64
	// Closed is the input closed.
	Closed bool
}

// OutputRead is where a read of an exec's output starts.
type OutputRead struct {
	// After is the offset the read starts after. Of a held command it also says
	// that the client has taken everything before it.
	After uint64
	// Tail, when non-zero, starts the read that many bytes before the end of the
	// output held, or at the earliest byte held if fewer are held, and is used
	// with a zero After.
	Tail uint64
	// Held is a read of a command started with ExecSpec.HoldOutput. Only its
	// client knows what it has taken, so a stream that broke after a chunk ends
	// the read with ExecStarted for the client to read again, and is not resumed
	// after the last chunk sent.
	Held bool
}

// OutputStream names which of the command's streams a chunk came from.
type OutputStream int

const (
	OutputStdout OutputStream = iota + 1
	OutputStderr
)

// OutputChunk is output of a command. Offset is the position of its first
// byte in the command's output as one sequence, stdout and stderr in the order
// they were received.
type OutputChunk struct {
	Stream OutputStream
	Offset uint64
	Data   []byte
}

// OutputGoneError is what reading exec output returns for an offset older than
// the output the guest still holds. The client resumes from Earliest.
type OutputGoneError struct{ Earliest uint64 }

func (e *OutputGoneError) Error() string {
	return fmt.Sprintf("the output before offset %d is no longer held; resume from %d", e.Earliest, e.Earliest)
}

// BootStepError is what Guest.Boot returns when the agent answered and one
// step of the boot failed. The guest stays up, refusing every call but a
// repeat of Boot (guest.md), so it is a different outcome from a call that did
// not reach the agent.
type BootStepError struct {
	Step   string
	Detail string
}

func (e *BootStepError) Error() string {
	return fmt.Sprintf("guest boot step %q failed: %s", e.Step, e.Detail)
}

// EntryKind is what a directory entry is.
type EntryKind int

const (
	EntryFile EntryKind = iota + 1
	EntryDirectory
	EntrySymlink
	EntryOther
)

// FileEntry is one entry of a guest directory. Size is in bytes.
type FileEntry struct {
	Path string
	Kind EntryKind
	Size uint64
}

// PatchOutcome is what a patch did.
type PatchOutcome int

const (
	// PatchApplied is a patch applied to a file at its base digest.
	PatchApplied PatchOutcome = iota + 1
	// PatchAlreadyApplied is a file already at the expected digest, left as it
	// is.
	PatchAlreadyApplied
)

// The errors a Guest returns, which the lifecycle maps to outcome kinds.
var (
	// ErrPodUnsupported is what Boot returns for a Pod-form boot description
	// sent to an agent that does not serve FeatureContainers: it would mount
	// nothing of the Pod, so the boot is refused before the description is sent.
	ErrPodUnsupported = errors.New("the Guest Agent does not serve " + FeatureContainers + ", which a Pod-form Machine needs")
	// ErrClaimsUnsupported is what Boot returns for a claim volume of an agent
	// that does not serve FeatureClaims, before the description is sent.
	ErrClaimsUnsupported = errors.New("the Guest Agent does not serve " + FeatureClaims + ", which a claim volume needs")
	// ErrContainerAbsent is a container the guest does not hold.
	ErrContainerAbsent = errors.New("the guest holds no such container")
	// ErrGuestUnreachable is a call that did not reach the Guest Agent.
	ErrGuestUnreachable = errors.New("the Guest Agent is not reachable")
	// ErrExecAbsent is an exec the guest holds no record of.
	ErrExecAbsent = errors.New("the guest has no such exec")
	// ErrExecNotRunning is a signal to a command that has ended.
	ErrExecNotRunning = errors.New("the exec is not running")
	// ErrSignalInvalid is a signal the guest does not take: a number that is
	// not a signal.
	ErrSignalInvalid = errors.New("not a signal number")
	// ErrInputInvalid is a write of input at an offset past what the guest has
	// taken.
	ErrInputInvalid = errors.New("the input offset is past what the guest has taken")
	// ErrExecLimit is a start the guest refuses because it already runs the most
	// commands it allows.
	ErrExecLimit = errors.New("the guest runs the most commands")
	// ErrPatternInvalid is a Search pattern the guest refuses because it is
	// not a valid glob; the reason names it.
	ErrPatternInvalid = errors.New("not a valid glob pattern")
	// ErrNotDirectory is a path that resolves to something that is not a
	// directory, where one is listed.
	ErrNotDirectory = errors.New("not a directory")
	// ErrFileAbsent is a path that names nothing.
	ErrFileAbsent = errors.New("no such file")
	// ErrNotRegular is a path that resolves to something that is not a regular
	// file.
	ErrNotRegular = errors.New("not a regular file")
	// ErrPatchPrecondition is a patch whose file is at neither the base nor the
	// expected digest.
	ErrPatchPrecondition = errors.New("the file is at neither the base nor the expected digest")
	// ErrFileChanged is a file whose content changed while it was read, so the
	// chunks sent are not what it held at any one moment.
	ErrFileChanged = errors.New("the file changed while it was read")
	// ErrDirectoryNotEmpty is a removal of a directory that holds anything.
	ErrDirectoryNotEmpty = errors.New("the directory is not empty")
	// ErrDiskInUse is a disk whose device the guest has mounted or holds, so
	// it is not released.
	ErrDiskInUse = errors.New("the guest is using the disk")
	// ErrDiskUnknown is a disk the guest never found. A disk it found and
	// released is not unknown.
	ErrDiskUnknown = errors.New("the guest has no record of the disk")
)

// GuestNetwork is what a guest is told of its network: the Machine's addresses,
// a gateway for each family and the resolvers.
type GuestNetwork struct {
	Addresses []netip.Addr
	Gateways  []netip.Addr
	Resolvers []netip.Addr
}

// CatchUp is what a restored guest is told (ADR 0016): the restore it is
// told of, fresh entropy to reseed from, the host's wall clock, and its new
// network, in that order.
type CatchUp struct {
	// RestoreID is the request ID of the restore, unique to it.
	RestoreID RequestID
	// Entropy is cryptographically random bytes drawn afresh for this restore.
	Entropy []byte
	// HostTime is the host's wall clock when the restore sent this.
	HostTime time.Time
	Network  GuestNetwork
	// Identity, when set, is the new identity the guest takes (ADR 0172); nil
	// keeps the snapshot's.
	Identity *GuestIdentity
}

// GuestIdentity is the name a guest gives itself and its machine ID.
type GuestIdentity struct {
	// Hostname is a DNS label (CheckHostname).
	Hostname string
	// MachineID is 32 lower-case hex digits drawn afresh for one restore.
	MachineID string
}

// WallClock is the host's wall clock, which a restored guest is set to.
type WallClock interface {
	Now() time.Time
}

// GuestBoot is the boot description: the filesystem UUIDs of the Machine's
// image and root disk, what to run and the network.
type GuestBoot struct {
	ImageUUID    string
	RootDiskUUID string
	Run          ExecSpec
	// User is the user the entrypoint runs as, in the OCI form; empty is root.
	User string
	// Files are placed in the guest before the entrypoint runs. Their content
	// may be secret.
	Files []PlacedFile
	// Probes are the checks of the workload the guest runs from the
	// entrypoint's start.
	Probes  []Probe
	Network GuestNetwork
	// HostDirectory is the directory the agent mounts from the virtio-fs device
	// tagged HostDirectoryTag, nil for none (ADR 0110).
	HostDirectory *HostDirectory
	// Clock is the host's wall clock. The Guest reads it as it sends the
	// request, after the agent answers and not before, because the agent
	// listens some time after the VMM starts, and the guest sets its clock to
	// the reading (ADR 0044). A nil Clock sends no time and leaves the guest's
	// clock as its kernel set it.
	Clock WallClock
	// Pod is set for a Pod-form Machine, whose guest mounts the root disk
	// alone, takes no image and runs nothing: ImageUUID and Run are then unset.
	Pod *GuestPod
}

// IDs are a uid and a gid as a guest numbers them: the user a Machine's
// entrypoint runs as, or the owner a write gives a file (ADR 0075).
type IDs struct {
	UID uint32
	GID uint32
}

// noChange is the id chown reads as leaving the owner or the group as it was,
// so no owner may name it.
const noChange = math.MaxUint32

// checkOwner refuses an owner that names noChange. A nil owner is none.
func checkOwner(owner *IDs) error {
	if owner != nil && (owner.UID == noChange || owner.GID == noChange) {
		return fail(ErrInvalid, "the owner %d:%d names %d, which chown reads as no change", owner.UID, owner.GID, uint32(noChange))
	}
	return nil
}

// GuestSize is what a guest reports of its size: the vCPUs online and the
// memory its kernel holds, in bytes.
type GuestSize struct {
	VCPUs       uint32
	MemoryBytes uint64
}

// Every call of Guest that acts inside the guest's root acts on a container's
// root instead when its context names one (WithContainer): the exec calls, the
// file calls, ApplyPlugins and WatchProbes. A context that names none acts on
// the guest's own root.
//
// Guest is the conversation with the Guest Agent inside a Machine, over the
// channel the Driver's VMM provides. Calls other than Health reach a guest that
// is Running; the lifecycle checks that and the port does not. A call that did
// not reach the guest returns ErrGuestUnreachable.
type Guest interface {
	// Health returns nil when the agent answers.
	Health(ctx context.Context, id MachineID) error
	// Boot learns the agent's version and the features both serve, sends the
	// boot description and returns when the entrypoint runs, with the uid and
	// gid the guest resolved the entrypoint's user to. Repeating it is safe,
	// and a repeat does not move the guest's clock again.
	Boot(ctx context.Context, id MachineID, boot GuestBoot) (GuestBooted, error)
	// CreateContainer, StartContainer, StopContainer and DeleteContainer are
	// the container calls of a Pod-form guest (guest.md; feature
	// FeatureContainers). Each answers with the container as the guest holds it,
	// but DeleteContainer, which answers nothing, and returns
	// ErrContainerAbsent for a container the guest does not hold. StopContainer
	// signals the container's process (zero is SIGTERM) and kills every process
	// of its cgroup when the grace period passes.
	CreateContainer(ctx context.Context, id MachineID, container GuestContainer) (GuestContainerStatus, error)
	StartContainer(ctx context.Context, id MachineID, name string) (GuestContainerStatus, error)
	StopContainer(ctx context.Context, id MachineID, name string, signal int32, grace time.Duration) (GuestContainerStatus, error)
	DeleteContainer(ctx context.Context, id MachineID, name string) error
	// SyncClaims has the guest write out what it holds of its claim volumes,
	// however long that takes, and FreezeClaims has it freeze their filesystems,
	// whole on their disks, until ThawClaims or for 10 seconds from the call
	// (guest.md; feature FeatureClaims). CatchUp thaws them too. Repeating each
	// is safe.
	SyncClaims(ctx context.Context, id MachineID) error
	FreezeClaims(ctx context.Context, id MachineID) error
	ThawClaims(ctx context.Context, id MachineID) error
	// CatchUp brings a restored guest up to date and returns when it has caught
	// up. Repeating it with the same restore ID is safe (ADR 0016).
	CatchUp(ctx context.Context, id MachineID, catchUp CatchUp) error
	// Exec starts the command under the exec identifier. A repeat of an
	// identifier returns its record and runs nothing.
	Exec(ctx context.Context, id MachineID, exec ExecID, spec ExecSpec) (ExecRecord, error)
	// ReadExecOutput sends the chunks that end after the offset, in order, then
	// returns the exec's record, whose Status is ExecStarted while the command
	// runs. An offset before the guest's earliest held is an *OutputGoneError.
	// It returns ErrExecAbsent for an exec the guest does not hold.
	ReadExecOutput(ctx context.Context, id MachineID, exec ExecID, read OutputRead, send func(OutputChunk) error) (ExecRecord, error)
	// WatchProbes sends the result of every probe the guest runs, as the guest
	// reports them: the current results on open and then each change. It
	// returns nil when the guest ends the stream, which it does after the
	// entrypoint has ended and the final results are sent, and returns an error
	// when the stream broke or could not be opened, which a repeat call
	// recovers from, since the current results are sent again on open.
	WatchProbes(ctx context.Context, id MachineID, send func(ProbeResult) error) error
	// Signal delivers the signal, a number as on Linux, to the exec's command.
	// It returns ErrExecAbsent for an exec the guest does not hold,
	// ErrExecNotRunning for a command that has ended and ErrSignalInvalid for a
	// number that is not a signal.
	Signal(ctx context.Context, id MachineID, exec ExecID, signal int32) error
	// WriteExecInput writes data at the offset of the command's input and
	// closes the input when close is set, and returns how much the guest has
	// taken, which is less than the offset plus the length of data when the
	// command did not read in time. A repeat of bytes already taken writes
	// nothing. It returns ErrExecAbsent for an exec the guest does not hold,
	// ErrExecNotRunning for a command that has ended, was started with no input
	// or has its input closed, and ErrInputInvalid for an offset past what the
	// guest has taken.
	WriteExecInput(ctx context.Context, id MachineID, exec ExecID, offset uint64, data []byte, closeInput bool) (ExecInput, error)
	// ResizeTerminal sets the window size of the terminal of a command started
	// with ExecSpec.Terminal; the guest's kernel tells the command's
	// foreground process group. A repeat sets the same size again. It returns
	// ErrExecAbsent for an exec the guest does not hold and ErrExecNotRunning
	// for a command that has ended or was started with no terminal.
	ResizeTerminal(ctx context.Context, id MachineID, exec ExecID, size TerminalSize) error
	// ReadFile sends the file's content in chunks. A nil error says that they are
	// what the file held at one moment, where the guest serves FeatureWholeRead;
	// a file whose content changed ends the read as ErrFileChanged. A connection
	// that breaks after a chunk was sent ends it as ErrGuestUnreachable.
	ReadFile(ctx context.Context, id MachineID, path string, send func(chunk []byte) error) error
	// WriteFile replaces the file with what content yields until io.EOF. Any
	// other error from content leaves the old content whole. A non-nil owner
	// is given the file; nil keeps the owner of the file it replaces.
	WriteFile(ctx context.Context, id MachineID, path string, owner *IDs, content io.Reader) error
	// PatchFile applies the patch to a file at the base digest, giving it a
	// non-nil owner, and leaves a file at the expected digest as it is. Any
	// other digest is ErrPatchPrecondition.
	PatchFile(ctx context.Context, id MachineID, path, baseDigest, expectedDigest string, owner *IDs, patch []byte) (PatchOutcome, error)
	// RemoveFile removes the file, link or other entry at path, or the
	// directory there when it is empty, following no link at any component.
	// A path that names nothing is ErrFileAbsent, a directory that is not
	// empty ErrDirectoryNotEmpty, and a link or a non-directory at a
	// component other than the last ErrNotDirectory.
	RemoveFile(ctx context.Context, id MachineID, path string) error
	// ListFiles sends the entries of the directory in runs, one run to a
	// message of the guest's, sorted by path across the runs. send is not
	// called with an empty run.
	ListFiles(ctx context.Context, id MachineID, path string, send func(entries []FileEntry) error) error
	// SearchFiles sends the paths under path that match the pattern, in runs
	// sorted across the runs, as ListFiles does. The pattern is a glob
	// (runtime-api.md §Guest access); one the guest refuses is
	// ErrPatternInvalid.
	SearchFiles(ctx context.Context, id MachineID, path, pattern string, send func(paths []string) error) error
	// Terminate asks the agent to apply its Termination rule (guest.md): send
	// SIGTERM to the entrypoint, or end the Machine when none runs. It returns
	// when the agent has taken the request, not when the Machine has ended, and
	// it is the one call a guest that has not booted also serves. Repeating it
	// is safe.
	Terminate(ctx context.Context, id MachineID) error
	// FindDisk asks the agent to find the block device of a disk the Driver has
	// just hot-plugged and to record it under the disk's ID (ADR 0022). It is
	// served before the guest has booted. A failure means the guest did not
	// find exactly one new device. Repeating it for a disk it holds is safe, and
	// for a disk it released it rescans, as for a new one. A non-empty MountPath
	// has the agent mount the disk there (ADR 0053); a repeat carries the same
	// MountPath and ReadOnly.
	FindDisk(ctx context.Context, id MachineID, a DiskAttachment) error
	// ApplyPlugins asks the agent to merge the plugins, the whole list, the
	// first lowest, and returns the exec each service runs under. A plugin
	// built for another base is a *PluginRefusedError, and the guest changed
	// nothing.
	ApplyPlugins(ctx context.Context, id MachineID, plugins []GuestPlugin) ([]PluginServiceExec, error)
	// GrowDisk asks the agent to read the device size of a disk it found and
	// to grow the ext4 filesystem mounted from it to that size (ADR 0050,
	// 0055), and returns the device size the guest sees. A disk with no mount
	// only has its size read. Repeating it grows nothing, so it is safe, and a
	// size below the one the Driver was told means the guest has not yet seen
	// the change: the caller asks again. A disk the agent never found or has
	// released is ErrDiskUnknown.
	GrowDisk(ctx context.Context, id MachineID, disk DiskID) (uint64, error)
	// OnlineVcpus asks the agent to bring online the vCPUs the Driver has just
	// hot-plugged, up to vcpus, and returns how many are online and the memory
	// the guest holds (ADR 0029). It onlines only a CPU that is present and
	// offline, so a count the VMM has not yet presented comes back lower than
	// asked, which is not an error: the caller asks again. It is served before
	// the guest has booted. A vcpus of zero is refused. Repeating it is safe
	// and returns the same counts.
	OnlineVcpus(ctx context.Context, id MachineID, vcpus uint32) (GuestSize, error)
	// ReleaseDisk asks the agent to release the device it recorded for the
	// disk, so the Driver may unplug it. It returns ErrDiskInUse when the
	// device is mounted or held, and ErrDiskUnknown when the agent never found
	// the disk. A disk it already released is released again without effect, so
	// a repeat after a release succeeds.
	ReleaseDisk(ctx context.Context, id MachineID, disk DiskID) error
	// FindSharedMemory asks the agent to find the memory the Driver has just
	// attached (Driver.AttachSharedMemory), and ReleaseSharedMemory to let it go
	// so that the Driver may detach it; a program of the guest that still has it
	// mapped is ended by its next access. Both are served before the guest has
	// booted and are safe to repeat. An agent serves them where it named
	// FeatureSharedMemory, which the caller checks before it attaches: Firecracker
	// takes the device back only from a guest that let it go. A find, and that of
	// a disk too, scans the whole bus, so nothing may come between a release and
	// its detach.
	FindSharedMemory(ctx context.Context, id MachineID) error
	ReleaseSharedMemory(ctx context.Context, id MachineID) error
}

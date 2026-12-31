package machine

import (
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/keyedlock"
)

// Service is what the Machine lifecycle offers a driving adapter. Every call
// returns nil on success, or an *Error whose kind is one of the Err values.
// Calls on one Machine run one at a time; calls on different Machines run
// together, and share only short critical sections.
type Service interface {
	// Watch observes, until ctx ends, the Machines whose VMM ends with no call
	// asking it to, and moves each to Stopped with the reason
	// (runtime-api.md §Machine states). The composition site runs it after
	// Restore.
	Watch(ctx context.Context)
	// Restore rebuilds the lifecycle from the State Store after a restart and
	// reconciles its Machines against the live supervisors. The composition
	// site calls it once, before the fencing Reconcile and before any other
	// call. It waits for VMMs to end no longer than endBy, and leaves one that
	// has not to Watch.
	Restore(ctx context.Context, endBy time.Time) error
	// FindRestored has the guest of each Machine Restore left Running find
	// again what its VMM has, until ctx ends. It returns at once, holding those
	// Machines: a call on one waits for its guest, and a stop ends that wait.
	// The composition site calls it after the fencing Reconcile and before it
	// serves a call.
	FindRestored(ctx context.Context)
	// Create configures a Machine without booting it.
	Create(ctx context.Context, id MachineID, request RequestID, spec Spec) error
	Start(ctx context.Context, id MachineID) error
	// StartWith is Start for a Machine that takes the update's env and files in
	// place of the ones it holds, validated as Create validates them and
	// recorded before the boot (ADR 0052).
	StartWith(ctx context.Context, id MachineID, update RunUpdate) error
	// StartWithHardware is Start, or StartWith for a non-nil update, that
	// gives a Created or Stopped Machine the hardware for this start and its
	// later ones (ADR 0180 item 7). A Running Machine is ErrPreconditionFailed
	// unless the hardware equals its own; hardware the Driver's capabilities
	// do not report is ErrUnsupported.
	StartWithHardware(ctx context.Context, id MachineID, update *RunUpdate, hardware Hardware) error
	// Stop asks the guest to stop, waits up to grace, then forces the VMM down.
	Stop(ctx context.Context, id MachineID, grace time.Duration) error
	// ForceStop ends the Machine's VMM at once, with no request to the guest and
	// no grace period, as Stop does otherwise.
	ForceStop(ctx context.Context, id MachineID) error
	// Expire is ForceStop for a passed fencing expiry. It waits for the VMM no
	// longer than endBy: one not gone by then leaves its Machine Faulted for
	// Watch to go on with. It does nothing and reports false while a call holds
	// the Machine. What fails is on the Machine and in the log, not an error:
	// one Machine does not end the daemon.
	Expire(ctx context.Context, id MachineID, endBy time.Time) bool
	Pause(ctx context.Context, id MachineID) error
	Resume(ctx context.Context, id MachineID) error
	Delete(ctx context.Context, id MachineID) error
	Inspect(ctx context.Context, id MachineID) (Machine, error)
	// List returns every Machine on the node, ordered by identifier.
	List(ctx context.Context) ([]Machine, error)
	// Orphans returns the identifiers, ordered, of the supervisors found at
	// start under an identifier no record holds (ADR 0071). Each is left
	// running and untouched; one that has ended is no longer listed.
	Orphans(ctx context.Context) []MachineID
	// CreateDisk makes a disk of the size the node holds, at most once per
	// request ID, so that a Machine can be attached it, formatted as the
	// filesystem says; empty is ext4, and a value other than none and ext4 is
	// ErrInvalid. The same identifier under another request ID, size or
	// filesystem is ErrConflict.
	CreateDisk(ctx context.Context, disk DiskID, request RequestID, sizeBytes uint64, filesystem Filesystem) error
	// CreateDiskWithContents makes a disk with no filesystem that holds contents
	// from offset 0 (ADR 0060). The contents are at most MaxDiskContents. A
	// size of zero is the contents' length rounded up to DiskSectorSize; a size
	// below the length is ErrInvalid.
	CreateDiskWithContents(ctx context.Context, disk DiskID, request RequestID, sizeBytes uint64, contents []byte) error
	// ListDisks returns every disk the node holds, root disks included, with
	// the Machine that holds each, ordered by identifier.
	ListDisks(ctx context.Context) ([]DiskInfo, error)
	// DeleteDisk removes the disk. An absent disk succeeds; a disk with a
	// holder, a root disk among them, is refused with ErrPreconditionFailed.
	DeleteDisk(ctx context.Context, disk DiskID) error
	// ResizeDisk grows the disk to sizeBytes (ADR 0055). A disk the node does
	// not hold is ErrNotFound and a size below the disk's is ErrInvalid; an
	// equal size succeeds and changes nothing. A disk no Machine holds, or one a
	// Created or Stopped Machine holds, has its file grown, and the guest grows
	// the ext4 filesystem when it next mounts the disk. A disk a Running Machine
	// holds is grown live, when the Driver reports CapabilityDiskResize and the
	// disk is not the root disk, and the call returns once the guest sees the
	// new size and has grown the filesystem. Any other holder or state is
	// ErrPreconditionFailed.
	ResizeDisk(ctx context.Context, disk DiskID, sizeBytes uint64) error
	AttachDisk(ctx context.Context, id MachineID, attachment DiskAttachment) error
	DetachDisk(ctx context.Context, id MachineID, disk DiskID) error
	// SetResources sets the Machine's resources, and its ceiling when one is
	// given: a ceiling figure of zero is left as the Machine holds it
	// (ADR 0029).
	SetResources(ctx context.Context, id MachineID, target, ceiling Resources) error
	// SetNetworkPolicy replaces the Machine's network policy (ADR 0163). A
	// Running or Paused Machine's tap takes it before its record does; a
	// Created or Stopped Machine's record takes it for the next start. A
	// policy equal to the one in effect succeeds and changes nothing, and a
	// failure leaves the one in effect.
	SetNetworkPolicy(ctx context.Context, id MachineID, policy NetworkPolicy) error
	// AttachLayer and DetachLayer attach and detach the node's plugin layer of
	// the digest, read-only and shared by any number of Machines (ADR 0180).
	// A node with no layer directory, and a Paused or Faulted Machine, are
	// ErrPreconditionFailed; a digest the directory holds no file of is
	// ErrNotFound.
	AttachLayer(ctx context.Context, id MachineID, digest string) error
	DetachLayer(ctx context.Context, id MachineID, digest string) error

	// AttachSharedMemory gives the Machine memory its guest shares with the host,
	// and DetachSharedMemory takes it back. OpenSharedMemory opens a Running
	// Machine's for reading; the caller closes the file.
	AttachSharedMemory(ctx context.Context, id MachineID, sizeBytes uint64) error
	DetachSharedMemory(ctx context.Context, id MachineID) error
	OpenSharedMemory(ctx context.Context, id MachineID) (OpenedMemory, error)
	// ApplyPlugins has the Running Machine's guest merge the plugins, the
	// whole list, and returns each service's exec. A layer the Machine has not
	// attached, a guest that did not name FeaturePlugins at its boot and a
	// plugin the guest refuses for its base are ErrPreconditionFailed.
	ApplyPlugins(ctx context.Context, id MachineID, plugins []Plugin) ([]PluginServiceExec, error)

	// CreateContainer creates a container in the Running Pod-form Machine, at
	// most once per request ID: the image is attached to the Machine read-only,
	// once however many containers use it, and the container's root is made.
	// An image-form Machine and a Machine that is not Running are
	// ErrPreconditionFailed, an image the node lacks ErrNotFound, and another
	// request under the name ErrConflict.
	CreateContainer(ctx context.Context, id MachineID, request RequestID, spec ContainerSpec) error
	// StartContainer starts the process of a Created container; a Running one
	// is a success, and an Exited one ErrPreconditionFailed.
	StartContainer(ctx context.Context, id MachineID, name string) error
	// StopContainer signals the process (zero is SIGTERM) and kills the
	// container's cgroup when the grace period passes. A container that does
	// not run is a success.
	StopContainer(ctx context.Context, id MachineID, name string, signal int32, grace time.Duration) error
	// DeleteContainer deletes a container that does not run with its writable
	// layer, and detaches its image when it was the last to use it. A container
	// the Machine does not have is a success.
	DeleteContainer(ctx context.Context, id MachineID, name string) error

	// The guest access calls act on a container's root when ctx names one
	// (WithContainer), and need the Machine Running and fail with
	// ErrPreconditionFailed otherwise.
	//
	// Exec starts a command under the exec identifier, at most once per request
	// ID, and returns its record. A command on a terminal is refused with
	// ErrPreconditionFailed on a Machine whose agent did not name
	// FeatureTerminal at its boot, since an agent without it would run the
	// command on pipes.
	Exec(ctx context.Context, id MachineID, exec ExecID, request RequestID, spec ExecSpec) (ExecRecord, error)
	// ReadExecOutput sends the output after the offset, or from tail bytes
	// before the end of the output the guest holds when tail is non-zero (with a
	// zero offset), and returns the exec's
	// record, whose Status is ExecStarted while the command runs. An offset the
	// guest no longer holds is an *OutputGoneError. The exec "entrypoint" is the
	// guest's own: Running it is asked of the guest; Stopped, Faulted, or
	// Running with a guest that no longer answers, its record is what the
	// Guest Agent wrote to the console log, and no output is sent.
	ReadExecOutput(ctx context.Context, id MachineID, exec ExecID, after, tail uint64, send func(OutputChunk) error) (ExecRecord, error)
	// SignalExec delivers the signal to the exec's command. The guest answers
	// for a command that has ended: ErrPreconditionFailed.
	SignalExec(ctx context.Context, id MachineID, exec ExecID, signal int32) error
	// WriteExecInput writes data at the offset of the input of a command started
	// with ExecSpec.Stdin, closing the input when closeInput is set, and returns
	// how much of the input the guest has taken. A repeat of what was taken
	// writes nothing. An exec that has ended, has no input or has it closed is
	// ErrPreconditionFailed, and an offset past what was taken ErrInvalid.
	WriteExecInput(ctx context.Context, id MachineID, exec ExecID, offset uint64, data []byte, closeInput bool) (ExecInput, error)
	// ResizeTerminal sets the window size of the terminal of a command started
	// with ExecSpec.Terminal. A size with a dimension of zero or above
	// MaxTerminalCells is ErrInvalid; a Machine whose agent did not name
	// FeatureTerminal at its boot, and an exec that has ended or runs on no
	// terminal, are ErrPreconditionFailed.
	ResizeTerminal(ctx context.Context, id MachineID, exec ExecID, size TerminalSize) error
	ReadFile(ctx context.Context, id MachineID, path string, send func(chunk []byte) error) error
	// WriteFile commits the whole content or leaves the old. A non-nil owner
	// is given the file, and one that names math.MaxUint32 is ErrInvalid.
	WriteFile(ctx context.Context, id MachineID, path string, owner *IDs, content io.Reader) error
	PatchFile(ctx context.Context, id MachineID, path, baseDigest, expectedDigest string, owner *IDs, patch []byte) error
	// RemoveFile removes the file, link or other entry at path, or the
	// directory there when it is empty. A path that names nothing succeeds;
	// a directory that is not empty, and a Machine whose agent did not name
	// FeatureRemoveFile at its boot, are ErrPreconditionFailed.
	RemoveFile(ctx context.Context, id MachineID, path string) error
	// ListFiles and SearchFiles send their result in runs as the guest sends
	// them and hold none of it, so no result is bounded by a message.
	ListFiles(ctx context.Context, id MachineID, path string, send func(entries []FileEntry) error) error
	SearchFiles(ctx context.Context, id MachineID, path, pattern string, send func(paths []string) error) error

	// Console opens a session to the console of a Running or Paused Machine,
	// otherwise ErrPreconditionFailed. What the guest writes to its console is
	// read from the session and what is written to it is the console's input.
	// Any number of sessions may be open at once and none changes the Machine.
	// The caller closes the session, and its context ending closes it too.
	Console(ctx context.Context, id MachineID) (io.ReadWriteCloser, error)
	// GuestPort opens a connection to a port a program in the guest of a
	// Running Machine listens on, otherwise ErrPreconditionFailed, as when
	// nothing listens there. The Guest Agent's port and those below it are
	// ErrInvalid. The caller closes the connection, which ends with the VMM. It
	// answers the Machine's run the connection is of (Machine.Run) too.
	GuestPort(ctx context.Context, id MachineID, port uint32) (net.Conn, string, error)

	// Snapshot holds the Running or Paused Machine's guest paused while the
	// Driver and the Snapshot Store take it, and returns it to its state.
	Snapshot(ctx context.Context, id MachineID, snapshot SnapshotID, request RequestID) error
	// RestoreSnapshot creates the Machine id, Running, from the snapshot, with
	// the policy as its network policy and routed as its routed prefixes (ADR
	// 0061; a snapshot carries none). It is gated as Start is.
	RestoreSnapshot(ctx context.Context, id MachineID, request RequestID, snapshot SnapshotID, policy NetworkPolicy, routed ...netip.Prefix) error
	// ListSnapshots returns every snapshot the node holds, ordered by
	// identifier.
	ListSnapshots(ctx context.Context) ([]SnapshotInfo, error)
	// DeleteSnapshot removes the snapshot and its files. An absent snapshot
	// succeeds. A snapshot a Snapshot or a restore call is using is refused
	// with ErrPreconditionFailed; a snapshot whose Machine exists is not.
	DeleteSnapshot(ctx context.Context, snapshot SnapshotID) error
	// RestoreSnapshotRef is RestoreSnapshot of the snapshot a reference names:
	// a digest no snapshot has is not found, and an identifier and a digest
	// that name two snapshots, or none, are a failed precondition. The cgroup,
	// in a form CgroupPath reads, is the restored Machine's as Create's is its
	// Machine's; empty is none, and a snapshot carries none.
	RestoreSnapshotRef(ctx context.Context, id MachineID, request RequestID, ref SnapshotRef, opts RestoreOptions, policy NetworkPolicy, routed ...netip.Prefix) error
	// DeleteSnapshotRef is DeleteSnapshot of the snapshot a reference names. A
	// digest no snapshot has names an absent snapshot; an identifier whose
	// snapshot has another digest is a failed precondition.
	DeleteSnapshotRef(ctx context.Context, ref SnapshotRef) error
	// SnapshotDigest returns the digest of the snapshot's manifest, or not
	// found.
	SnapshotDigest(ctx context.Context, snapshot SnapshotID) (string, error)

	// SnapshotDisk copies the disk the node holds into the disk snapshot, at
	// most once per request ID (ADR 0056). A disk a Running Machine holds is
	// copied with the Machine paused and returned to Running, and the copy is
	// crash-consistent; a disk no Machine holds, or a Created, Stopped or Paused
	// Machine holds, is copied as it is. Any other holder state is
	// ErrPreconditionFailed. The same snapshot identifier under another request ID
	// or disk is ErrConflict, and an unknown disk is ErrNotFound.
	SnapshotDisk(ctx context.Context, disk DiskID, snapshot DiskSnapshotID, request RequestID) error
	// CreateDiskFromSnapshot is CreateDisk for a disk that starts as a copy of the
	// disk snapshot and takes its filesystem: an unspecified filesystem or the
	// snapshot's is accepted and any other is ErrInvalid, as is a size below the
	// snapshot's. An unknown snapshot is ErrNotFound. The snapshot joins the
	// request ID, size and filesystem a repeat is compared against.
	CreateDiskFromSnapshot(ctx context.Context, disk DiskID, request RequestID, sizeBytes uint64, filesystem Filesystem, snapshot DiskSnapshotID) error
	// ReadDisk streams the bytes of a disk no Running or Paused Machine holds, or
	// of a disk snapshot, to the sink, and ends with their SHA-256 (ADR 0072). A
	// disk held in any state but Created and Stopped, or being changed or read
	// by another call, is ErrPreconditionFailed; an unknown disk or snapshot is
	// ErrNotFound. The source's own error, or the sink's, ends the call.
	ReadDisk(ctx context.Context, source DiskReadSource, sink DiskSink) error
	// CreateDiskFromStream makes a disk of the size and filesystem from the
	// extents the source yields, and publishes it only when they are the bytes
	// whose SHA-256 is the digest the source ends with (ADR 0072); otherwise the
	// call is ErrInvalid and no disk is left, as it is for a size of zero or
	// above MaxDiskBytes. A repeat reads its stream to the end: the same
	// identifier, request ID, size and filesystem with bytes of the digest the
	// disk was made with is success, and the identifier under anything else is
	// ErrConflict.
	CreateDiskFromStream(ctx context.Context, disk DiskID, request RequestID, sizeBytes uint64, filesystem Filesystem, extents DiskExtents) error
}

// machineLock is one Machine's lock and the number of calls using it, of them
// the stops that wait for it, and what ends the wait of its holder for them, nil
// for a holder that gives way to none. mu guards all but the lock.
type machineLock struct {
	sync.Mutex
	users   int
	stops   int
	giveWay func()
}

type service struct {
	// stopWaits holds, under mu, what ends the waits of a Machine's graceful
	// stops.
	stopWaits map[MachineID]chan struct{}
	// layers is nil where the node has no layer directory (ADR 0180).
	layers Layers
	// sharedMemory is nil where the node shares no memory with guests.
	sharedMemory SharedMemory
	// claims is nil where the node carries no claim volumes (ADR 0221).
	claims Claims
	// freezeBound and monotonic bound a pause over frozen claims.
	freezeBound time.Duration
	// sharedMemoryAnswer bounds each wait for the guest about its shared memory.
	sharedMemoryAnswer time.Duration
	monotonic          func() time.Time
	driver             Driver
	supervisor         Supervision
	network            Network
	disks              Disk
	images             ImageStore
	snapshots          SnapshotStore
	guest              Guest
	clock              WallClock
	store              StateStore
	permitter          StartPermitter
	// failedKept is how many failed attempts that left no Machine the node
	// remembers under their request IDs (ADR 0164).
	failedKept int
	// fences is nil where the node keeps no fences of Machines.
	fences Fences
	uids   *UIDs
	events Events
	// kernels are the guest kernels the node offers.
	kernels Kernels
	// bootFiles states whether the files of a boot set still have their
	// digests.
	bootFiles BootFileChecker
	// bootTimeout bounds the wait for the guest's boot in Start.
	bootTimeout time.Duration
	// resizeTimeout bounds the wait for the guest to bring the target's vCPUs
	// online in SetResources, and for the guest to see the new size of a disk
	// in ResizeDisk.
	resizeTimeout time.Duration
	// diskAnswer bounds a guest's answer about a disk, containersAnswer its
	// answers about the containers an Inspect asks for, and pluginsAnswer its
	// answer about a list of plugins. settleAnswer bounds all a guest is asked
	// when micad starts.
	diskAnswer, containersAnswer, pluginsAnswer, settleAnswer time.Duration
	// snapshotting has a place for each snapshot written at once.
	snapshotting chan struct{}
	// vmmEndPoll is how often Watch looks for a VMM that has ended.
	vmmEndPoll time.Duration
	// callTimeout bounds an accepted call; callContext applies it, detaching
	// the call from its caller. A test replaces callContext to run a call on the
	// caller's own context.
	callTimeout time.Duration
	callContext func(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc)
	// compensate is callContext's counterpart for compensating.
	compensate func(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc)

	// mu guards the maps below and every record's Machine pointer, and is held
	// only for map and pointer work, never across a port call. A Machine's
	// value is replaced and never changed, so a reader holding mu sees a whole
	// one.
	mu      sync.Mutex
	records map[MachineID]*Record
	locks   map[MachineID]*machineLock
	// execs are the exec entries micad keeps and their State Store copy.
	execs *execLedger
	// snapLocks serializes Snapshot against the restores of the same snapshot.
	// A call takes a Machine's lock before a snapshot's, and a snapshot's
	// before a lease on an image from the catalog (ADR 0067).
	snapLocks keyedlock.Locks[SnapshotID]
	// catalog holds the resources a Create or a restore names until it has
	// set the Machine's record (ADR 0067).
	catalog Catalog
	// diskLocks serializes the Create disk calls for one disk identifier, so a
	// repeat waits for the first call and answers from the lookup.
	diskLocks keyedlock.Locks[DiskID]
	// diskSnaps are the disk snapshots the node holds, or nil where it offers none.
	diskSnaps DiskSnapshotStore
	// held maps each disk to its one holder (ADR 0009).
	held map[DiskID]MachineID
	// orphans are the supervisors found at start under an identifier no record
	// holds, which are left running (ADR 0071); mu guards it.
	orphans map[MachineID]bool
	// following holds the follower of the probes of each Running or Paused
	// Machine that has probes, and the results it holds. mu guards it.
	following map[MachineID]*probeFollow
	// containerFollowing holds the follower of each Running container's probes,
	// by containerFollowKey; s.mu guards it.
	containerFollowing map[string]*probeFollow
	probeRetry         time.Duration
	// boot names the host's boot, or is nil where the node names none.
	boot BootIdentity
	// unfound has what the guest of each Machine is to find again after Restore; mu guards it.
	unfound map[MachineID]*unfound
	// restarts counts what Watch has begun and has not ended: restarts, ends of VMMs, and guests asked by
	// FindRestored.
	restarts sync.WaitGroup
	// endWarned is when the log last said that the VMM of a Machine marked
	// EndPending still does not end; mu guards it.
	endWarned map[MachineID]time.Time
	// hostDirs resolves a Machine's host directory, nil where the node allows
	// none (ADR 0110). hostDirMu is held by a Create that names a directory from
	// the check against the other Machines' to the setting of its record.
	hostDirs  HostDirectories
	hostDirMu sync.Mutex
}

// DefaultBootTimeout is how long Start waits for the guest's boot when the
// node names no other bound.
const DefaultBootTimeout = 2 * time.Minute

// DefaultResizeTimeout is how long SetResources waits for the guest to bring
// the vCPUs of a live resize online when the node names no other bound.
const DefaultResizeTimeout = 30 * time.Second

// DefaultCallTimeout is how long an accepted call may run, from the moment it
// holds its Machine's lock, when the node names no other bound. A Stop has its
// grace period on top.
const DefaultCallTimeout = 10 * time.Minute

// DefaultVMMEndPoll is how often Watch looks for a VMM that has ended when the
// node names no other interval.
const DefaultVMMEndPoll = time.Second

// WithVMMEndPoll sets how often Watch looks for a VMM that has ended. An
// interval that is not positive is ignored.
func WithVMMEndPoll(d time.Duration) Option {
	return func(s *service) {
		if d > 0 {
			s.vmmEndPoll = d
		}
	}
}

// WithBootIdentity gives the lifecycle the host's boot identity, by which a
// Machine with RestartOnBoot is recorded and restarted (ADR 0062). Without one
// no Machine is restarted.
func WithBootIdentity(b BootIdentity) Option {
	return func(s *service) { s.boot = b }
}

// bootID returns the host's boot identity, empty where there is none.
func (s *service) bootID() string {
	if s.boot == nil {
		return ""
	}
	return s.boot.BootID()
}

// WithCallTimeout bounds how long an accepted state-changing call runs,
// whatever the caller's context says. A bound that is not positive is ignored.
func WithCallTimeout(d time.Duration) Option {
	return func(s *service) {
		if d > 0 {
			s.callTimeout = d
		}
	}
}

// WithFailedAttemptsKept sets how many failed attempts that left no Machine
// the node remembers (ADR 0164). A figure that is not positive is ignored.
func WithFailedAttemptsKept(n int) Option {
	return func(s *service) {
		if n > 0 {
			s.failedKept = n
		}
	}
}

// WithResizeTimeout bounds how long SetResources waits for the guest to bring
// the target's vCPUs online after the Driver has resized, whatever the caller's
// context says. A bound that is not positive is ignored.
func WithResizeTimeout(d time.Duration) Option {
	return func(s *service) {
		if d > 0 {
			s.resizeTimeout = d
		}
	}
}

// accepted returns the context the steps of an accepted state-changing call
// run on, and its release. The caller's disconnect or deadline does not end it
// (runtime-api.md §Calling rules): a call completes or fails into the state its
// table row names. The lifecycle's own bound does end it, so a step that hangs
// cannot hold the Machine's lock forever; extra is added to the bound for a
// wait the caller asked for. It is the shape bootGuest uses for the boot.
func (s *service) accepted(ctx context.Context, extra time.Duration) (context.Context, context.CancelFunc) {
	return s.callContext(ctx, s.callTimeout+extra)
}

// compensationTimeout bounds the steps that put right what a failed call did,
// so they can run when the call's own bound has passed. It is short because
// each is one release or removal.
const compensationTimeout = 30 * time.Second

// compensating returns the context for the steps that undo what a call did
// before it failed: its resources released, its failure recorded, its guest
// resumed. It is the call's values on a context of its own, detached from the
// call's, so a call that the bound or the caller ended still reaches the state
// its row names.
func (s *service) compensating(ctx context.Context) (context.Context, context.CancelFunc) {
	return s.compensate(ctx, compensationTimeout)
}

// detached is a context that carries ctx's values but not its cancellation,
// ended after bound.
func detached(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), bound)
}

// Option changes how the lifecycle behaves from its defaults.
type Option func(*service)

// WithBootTimeout bounds how long Start waits for the guest to finish booting,
// whatever the caller's context says. A bound that is not positive is ignored.
func WithBootTimeout(d time.Duration) Option {
	return func(s *service) {
		if d > 0 {
			s.bootTimeout = d
		}
	}
}

// WithKernels sets the guest kernels the node offers (ADR 0045). Without it
// the node offers none, and Create and Start refuse.
func WithKernels(k Kernels) Option {
	return func(s *service) { s.kernels = k }
}

// WithBootFiles sets the check that Start makes of the files of the boot set an
// OS-form Machine names (ADR 0058). Without it the files are not checked.
func WithBootFiles(check BootFileChecker) Option {
	return func(s *service) { s.bootFiles = check }
}

// WithDiskSnapshots sets the store of disk snapshots (ADR 0056). Without it
// the node offers none, and the disk snapshot calls are ErrUnsupported.
func WithDiskSnapshots(d DiskSnapshotStore) Option {
	return func(s *service) { s.diskSnaps = d }
}

// NewService returns the lifecycle over the given ports. uids is the node's
// allocator of VMM users (ADR 0015), shared with every other holder of one;
// Restore fills it from the stored records. Every state
// change and every event the Driver raises goes to events.
func NewService(driver Driver, supervisor Supervision, network Network, disks Disk, images ImageStore, snapshots SnapshotStore, guest Guest, clock WallClock, store StateStore, permitter StartPermitter, uids *UIDs, events Events, options ...Option) Service {
	driver.Observe(events.Reported)
	s := &service{
		bootTimeout:        DefaultBootTimeout,
		callTimeout:        DefaultCallTimeout,
		vmmEndPoll:         DefaultVMMEndPoll,
		resizeTimeout:      DefaultResizeTimeout,
		diskAnswer:         diskAnswer,
		containersAnswer:   containersAnswer,
		pluginsAnswer:      pluginsAnswer,
		settleAnswer:       settleAnswer,
		snapshotting:       make(chan struct{}, snapshotsAtOnce),
		catalog:            noCatalog{},
		freezeBound:        freezeBound,
		sharedMemoryAnswer: sharedMemoryAnswer,
		monotonic:          time.Now,
		callContext:        detached,
		compensate:         detached,
		driver:             driver,
		supervisor:         supervisor,
		network:            network,
		disks:              disks,
		images:             images,
		snapshots:          snapshots,
		guest:              guest,
		clock:              clock,
		execs:              newExecLedger(store, guest),
		store:              store,
		permitter:          permitter,
		uids:               uids,
		events:             events,
		records:            make(map[MachineID]*Record),
		locks:              make(map[MachineID]*machineLock),
		unfound:            make(map[MachineID]*unfound),
		endWarned:          make(map[MachineID]time.Time),
		held:               make(map[DiskID]MachineID),
		following:          make(map[MachineID]*probeFollow),
		containerFollowing: make(map[string]*probeFollow),
		probeRetry:         DefaultProbeRetry,
		failedKept:         DefaultFailedAttemptsKept,
	}
	for _, o := range options {
		o(s)
	}
	return s
}

// lock serializes the calls on one Machine and returns the unlock. The entry
// exists while a call holds or waits for it and is removed by the last one,
// so the map holds only the identifiers being called now.
func (s *service) lock(id MachineID) func() {
	l, leave := s.enter(id)
	l.Lock()
	return func() {
		l.Unlock()
		leave()
	}
}

// tryLock is lock for a caller that does not wait: it reports false, holding
// nothing, when a call holds the Machine.
func (s *service) tryLock(id MachineID) (func(), bool) {
	l, leave := s.enter(id)
	if !l.TryLock() {
		leave()
		return nil, false
	}
	return func() {
		l.Unlock()
		leave()
	}, true
}

// enter counts a user of the Machine's lock, creating the lock for the first,
// and returns it with the function that stops counting.
func (s *service) enter(id MachineID) (*machineLock, func()) {
	s.mu.Lock()
	l, ok := s.locks[id]
	if !ok {
		l = new(machineLock)
		s.locks[id] = l
	}
	l.users++
	s.mu.Unlock()
	return l, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(s.locks, id)
		}
	}
}

func (s *service) lookup(id MachineID) (*Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	return rec, ok
}

// machine returns the record of an existing Machine.
func (s *service) machine(id MachineID) (*Record, error) {
	rec, ok := s.lookup(id)
	if !ok || rec.Machine == nil {
		return nil, fail(ErrNotFound, "no Machine %q", id)
	}
	return rec, nil
}

// setMachine makes m the record's Machine, the one place a state is committed,
// and reports a changed state, or a first one, to Events. A call holds the
// Machine's lock here, so the events of one Machine come in the order its
// states were committed.
func (s *service) setMachine(rec *Record, m *Machine) {
	s.mu.Lock()
	changed := rec.Machine == nil || rec.Machine.State != m.State
	rec.Machine = m
	s.mu.Unlock()
	// The probes are followed while the Machine is Running or Paused: a Paused
	// guest is frozen and sends nothing, and the results held stay what is
	// reported. In any other state they are not followed and not kept.
	switch m.State {
	case StateRunning:
		s.followProbes(rec.ID, m.Probes)
		for _, c := range m.Containers {
			if c.State == ContainerRunning {
				s.followContainerProbes(rec.ID, c.Name, c.Probes)
			} else {
				s.unfollowContainerProbes(rec.ID, c.Name)
			}
		}
	case StatePaused:
	default:
		s.unfollowProbes(rec.ID)
	}
	if changed {
		if m.State == StateStopped || m.State == StateFaulted {
			// The VMM has ended or cannot be vouched for: what ran in it is cut short.
			s.execs.cutShort(rec.ID, endedWith(m.State))
		}
		s.events.StateChanged(rec.ID, m.State)
	}
}

// commit durably records next and, only then, makes it the Machine's state. A
// state that ends the run is recorded with the commands it cuts short, in one
// step.
func (s *service) commit(ctx context.Context, rec *Record, next Machine) error {
	if next.State != StateRunning && next.State != StatePaused {
		// A Machine that is not running has no run for a boot to end (ADR 0062).
		next.StartedInBoot = ""
	}
	return s.record(ctx, rec, next)
}

// record is commit without the rule on StartedInBoot, for the start that sets it.
func (s *service) record(ctx context.Context, rec *Record, next Machine) error {
	next = next.clone()
	if next.State != StateFaulted {
		next.EndPending = false
	}
	if next.State == StateStopped || next.State == StateFaulted {
		// What ran in the VM is cut short: each container ends with 255.
		next = next.endContainers(s.clock.Now())
	}
	s.mu.Lock()
	ends := (rec.Machine == nil || rec.Machine.State != next.State) && (next.State == StateStopped || next.State == StateFaulted)
	s.mu.Unlock()
	if err := s.execs.save(ctx, Record{ID: rec.ID, Machine: &next, Request: rec.Request}, ends); err != nil {
		return err
	}
	s.setMachine(rec, &next)
	return nil
}

// unrecorded handles an effect that happened but whose state could not be
// recorded: micad cannot establish the Machine's state, so it is Faulted.
func (s *service) unrecorded(rec *Record, err error) error {
	faulted := rec.Machine.clone()
	faulted.State = StateFaulted
	faulted.FailureReason = "the Machine's state could not be recorded: " + err.Error()
	s.setMachine(rec, &faulted)
	return fail(ErrFailed, "%s", faulted.FailureReason)
}

func (s *service) requireNotFaulted(m Machine, call string) error {
	if m.State == StateFaulted {
		return fail(ErrPreconditionFailed, "Machine %q is Faulted; %s does not apply, only stop and delete do", m.ID, call)
	}
	return nil
}

// claim makes id the holder of the disks, all or none, and reports the first
// disk another holder has, with that holder. A disk its claimant already holds
// is a conflict too: the caller decides what a repeat means.
func (s *service) claim(id MachineID, disks ...DiskID) (taken DiskID, holder MachineID, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range disks {
		if h, held := s.held[d]; held {
			return d, h, false
		}
	}
	for _, d := range disks {
		s.held[d] = id
	}
	return "", "", true
}

func (s *service) release(disks ...DiskID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range disks {
		delete(s.held, d)
	}
}

func (s *service) Inspect(ctx context.Context, id MachineID) (Machine, error) {
	s.settleContainers(ctx, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok || rec.Machine == nil {
		return Machine{}, fail(ErrNotFound, "no Machine %q", id)
	}
	m := rec.Machine.clone()
	m.Driver = s.driver.Info()
	m.VMMVersion = m.runningVMM(m.Driver)
	m.ProbeResults = s.probeResultsOf(&m)
	return m, nil
}

func (s *service) List(ctx context.Context) ([]Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Machine
	for _, rec := range s.records {
		if rec.Machine != nil {
			m := rec.Machine.clone()
			m.Driver = s.driver.Info()
			m.VMMVersion = m.runningVMM(m.Driver)
			m.ProbeResults = s.probeResultsOf(&m)
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b Machine) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return out, nil
}

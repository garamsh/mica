package machine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrSnapshotAbsent is what SnapshotStore.Get returns for a snapshot the node
// does not hold.
var ErrSnapshotAbsent = errors.New("snapshot not held by the node")

// ErrSnapshotExists is what SnapshotStore.Put returns for an identifier that
// already names a snapshot.
var ErrSnapshotExists = errors.New("snapshot already held by the node")

// SnapshotID is the client-chosen identifier of a snapshot.
type SnapshotID string

// SnapshotCompat is what a snapshot records of the node that made it, and what
// a restore is checked against. A snapshot does not move to another VMM, to
// another version of it or to another CPU model (driver.md).
type SnapshotCompat struct {
	Driver       string
	Version      string
	CPUModel     string
	KernelDigest string
	// KernelName is the name the Machine recorded for its kernel; empty for a
	// Machine that recorded none (ADR 0045).
	KernelName string
}

// SnapshotSpec is what a snapshot keeps of a Machine's Spec: the image, the
// resources, their ceiling and the root disk size, the memory its VMM booted
// with, which a live resize of the restored Machine needs (ADR 0029), and the
// run configuration the Machine was created with, which the restored Machine
// boots with later (ADR 0051). It has no field for a network policy, since a
// snapshot's Machine is new, with a policy of its own.
//
// Env values and file content may be secret. They are in the snapshot's record
// and in what the Snapshot Store's Get returns, and in no listing: a record
// written before the run configuration was kept has none of it.
type SnapshotSpec struct {
	Image           ImageDigest
	Resources       Resources
	Ceiling         Resources
	BootMemoryBytes uint64
	RootDiskBytes   uint64
	Command         []string
	Args            []string
	Env             []EnvVar
	User            string
	Files           []PlacedFile
	WorkingDir      string
	Probes          []Probe
	// Annotations are the Machine's (ADR 0073); a restored Machine holds the
	// same. Absent from a record written before they existed.
	Annotations map[string]string
	// Pod is a Pod-form Machine's volumes, nil for any other Machine; the
	// snapshot has no Image then, and records the images it attached in
	// Snapshot.Images.
	Pod *PodSpec
}

// SnapshotDisk is a disk its Machine had attached when the snapshot was taken,
// and what its file showed then. A restore takes the disk only while its file
// shows the same (ADR 0041).
type SnapshotDisk struct {
	Disk     DiskID
	ReadOnly bool
	// MountPath is where the guest mounted the disk; a restore mounts it there
	// again (ADR 0053).
	MountPath string
	SizeBytes uint64
	ModTime   time.Time
}

// Snapshot is the record of a snapshot: the Machine it came from, the request
// that made it, what it takes to boot it again and what it is compatible with.
type Snapshot struct {
	ID      SnapshotID
	Machine MachineID
	Request RequestID
	Spec    SnapshotSpec
	// RootDiskUUID is the filesystem UUID of the root disk the guest was
	// running on, which a restored guest still expects.
	RootDiskUUID string
	// MAC is the guest's MAC, which a restored guest keeps (ADR 0011).
	MAC string
	// Entrypoint is the uid and gid the Machine's entrypoint ran as, which a
	// restored Machine reports (ADR 0075). It is nil when the Machine had none,
	// and in a record written before it existed.
	Entrypoint *IDs
	// Agent is what the Machine's Guest Agent said of itself at its boot, which
	// a restored Machine keeps, since its memory holds the same agent. It is nil
	// when the Machine had none, and in a record written before it existed.
	Agent  *GuestAgent
	Compat SnapshotCompat
	// Disks are the disks the Machine had attached, in the order it listed
	// them. A snapshot made before they were recorded has none.
	Disks []SnapshotDisk
	// Layers are the plugin layers the Machine had attached, in the order it
	// listed them, which a restore attaches again (ADR 0184). A snapshot made
	// before they were recorded has none.
	Layers []Layer
	// SharedMemoryBytes is the size of the memory the guest shared with the host,
	// zero for none. The VMM's saved state has the device and not its bytes, so a
	// restore gives it new memory of this size and of no other.
	SharedMemoryBytes uint64
	// Images are the images a Pod-form Machine had attached, with the
	// filesystem UUIDs its guest holds them by, and Containers its containers
	// as they stood; a restore attaches the same images and holds the same
	// containers (ADR 0193). Empty for any other Machine.
	Images     []Layer
	Containers []Container
	// Claims are the states the disks of the Machine's claim volumes were in,
	// which a restore needs them to be in still (ADR 0221).
	Claims []SnapshotClaim
	// CreatedAt is when the snapshot was stored, written into its record by
	// Put. It is the zero time in a record written before it existed.
	CreatedAt time.Time
	// Digest is the digest of the snapshot's OCI manifest, its reference to a
	// client (ADR 0118 item 8). The store sets it; Put ignores it.
	Digest string
}

// SnapshotRef names a snapshot by its identifier, by the digest of its
// manifest, or by both, which must name the same snapshot.
type SnapshotRef struct {
	ID     SnapshotID
	Digest string
}

// CheckSnapshotDigest refuses a digest that is not an OCI SHA-256 digest in
// lower-case hex.
func CheckSnapshotDigest(digest string) error {
	h, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return fmt.Errorf("%q is not a sha256 digest", digest)
	}
	return nil
}

// SnapshotInfo is a snapshot's record and what the store holds of it.
type SnapshotInfo struct {
	Snapshot
	// SizeBytes is the disk space the store's files for the snapshot occupy:
	// allocated blocks, summed over the blobs it holds, each once, a blob it
	// shares with another snapshot included, and its unpacked files.
	SizeBytes uint64
}

// SnapshotFiles are the files a snapshot holds: the Driver's own, opaque to
// the inside, and a copy of the Machine's root disk, so that memory and disk
// are one pair.
type SnapshotFiles struct {
	// State are the files the Driver wrote in the run directory. The store
	// may move them. A Driver names them the same on every Snapshot of a
	// Machine, so the files a failed attempt left are written over by the
	// next one.
	State []string
	// RootDisk is the path of the Machine's own root disk, which is running. The
	// store copies it and never moves or changes it.
	RootDisk string
}

// StateIndexSuffix is appended to the path of a state file the store gives as
// its StateIndex (ADR 0177).
const StateIndexSuffix = ".chunks"

// StateIndex is where the bytes of a state file are stored: SizeBytes long, of
// Chunks in order and apart, and zero wherever no chunk covers it.
type StateIndex struct {
	SizeBytes int64        `json:"sizeBytes"`
	Chunks    []StateChunk `json:"chunks"`
}

// StateChunk is SizeBytes of a state file at Offset, held from its start by the
// host file at Path, whose SHA-256, in hex, is SHA256. Nothing has checked the
// file against the digest when the index is given: its reader does.
type StateChunk struct {
	Offset    int64  `json:"offset"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
	Path      string `json:"path"`
}

// SnapshotStore is the conversation with the node's snapshots: the files of
// each and its record.
type SnapshotStore interface {
	// Put takes the files in and records the snapshot, all or nothing, or
	// returns ErrSnapshotExists. It copies RootDisk and may move State; on an
	// error nothing of the snapshot is left, and State is left where it was.
	Put(ctx context.Context, snapshot Snapshot, files SnapshotFiles) error
	// Get returns the snapshot and where its files are now, or
	// ErrSnapshotAbsent. A state file whose name is in indexed is not made
	// whole: in its place, at its path with StateIndexSuffix appended, is its
	// StateIndex, whose chunks the Machine's user can read (ADR 0177).
	Get(ctx context.Context, id SnapshotID, indexed ...string) (Snapshot, SnapshotFiles, error)
	// Record returns the snapshot without making its files readable, or
	// ErrSnapshotAbsent.
	Record(ctx context.Context, id SnapshotID) (Snapshot, error)
	// Resolve returns the identifier of the snapshot whose manifest has the
	// digest, or ErrSnapshotAbsent.
	Resolve(ctx context.Context, digest string) (SnapshotID, error)
	// List returns every snapshot the store holds, ordered by identifier. A
	// snapshot being put or removed at the time is either in it or not.
	List(ctx context.Context) ([]SnapshotInfo, error)
	// Remove deletes the snapshot and its files. Removing an absent snapshot
	// succeeds.
	Remove(ctx context.Context, id SnapshotID) error
}

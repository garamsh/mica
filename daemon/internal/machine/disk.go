package machine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrDiskAbsent is what Disk.Locate, Give and Reclaim return for a disk the node does not hold.
var ErrDiskAbsent = errors.New("disk not held by the node")

// ErrDiskExists is what Disk.Create, CreateRoot and CreateRootFrom return for
// an identifier a disk file already has.
var ErrDiskExists = errors.New("disk already held by the node")

// ErrDiskStreamMismatch is what Disk.CreateFromExtents returns for extents that
// are not the disk the entry says: past its size, out of order, or of another
// SHA-256.
var ErrDiskStreamMismatch = errors.New("the extents are not the disk asked for")

// ErrDiskInvalid is what Disk.Create returns for an identifier that cannot
// name a disk file.
var ErrDiskInvalid = errors.New("not a disk identifier")

// RootDiskID is the identifier of a Machine's root disk. The inside holds the
// name before it asks the Disk port to publish the file, so no call removes the
// disk between the two.
func RootDiskID(id MachineID) DiskID { return DiskID(string(id) + "-root") }

// maxNameBytes is the longest name one path component holds.
const maxNameBytes = 255

// TempDiskPrefix starts the name of a file the Disk adapter builds a disk in.
// No disk identifier starts with it.
const TempDiskPrefix = "tmp-"

// ValidDiskID reports whether id can name a disk file of the node: it is not
// empty, ".", ".." or a name starting with "tmp-", has no "/" or NUL, and is at
// most 255 bytes.
func ValidDiskID(id DiskID) bool {
	s := string(id)
	if s == "" || s == "." || s == ".." || strings.HasPrefix(s, TempDiskPrefix) || len(s) > maxNameBytes {
		return false
	}
	return !strings.ContainsAny(s, "/\x00")
}

// CheckMachineID returns nil when id can name what the node derives from a
// Machine identifier: a directory entry, and the root disk "<id>-root" as a
// disk identifier. Otherwise it returns the reason.
func CheckMachineID(id MachineID) error {
	s := string(id)
	switch {
	case s == "" || s == "." || s == "..":
		return fmt.Errorf("%q cannot name a directory entry", s)
	case !ValidDiskID(RootDiskID(id)):
		return fmt.Errorf("%q makes the root disk name %q, which is not a disk identifier", s, RootDiskID(id))
	}
	return nil
}

// Filesystem is what a disk's file holds: nothing, or an ext4 filesystem the
// node formatted (ADR 0053).
type Filesystem string

const (
	FilesystemNone Filesystem = "none"
	FilesystemExt4 Filesystem = "ext4"
)

// DiskEntry is a disk the node holds as the Disk adapter records it: the
// request that made it, which a root disk has none of, its size and its
// filesystem. A disk the adapter holds with no filesystem recorded is ext4.
type DiskEntry struct {
	ID         DiskID
	Request    RequestID
	SizeBytes  uint64
	Filesystem Filesystem
	// FromSnapshot is the disk snapshot the disk was made from, or empty. It is
	// part of what a repeated create is compared against.
	FromSnapshot DiskSnapshotID
	// ContentsDigest is the SHA-256, in hex, of the bytes the disk was made
	// holding, or empty for a disk made with none. It is part of what a repeated
	// create is compared against. A disk made with contents (ADR 0060) holds
	// the digest of at most 1 MiB, written at offset 0; a disk made from a
	// stream (ADR 0072) holds the digest of its whole size as a reader sees it.
	// A repeat of either kind finds the other's disk by the same identifier, and
	// the two kinds are equal only when the request ID, size, filesystem and
	// digest are, which two different kinds of bytes do not give.
	ContentsDigest string
}

// DiskInfo is a disk the node holds as ListDisks reports it: its size, its
// filesystem and the Machine that holds it, if any.
type DiskInfo struct {
	ID         DiskID
	SizeBytes  uint64
	Filesystem Filesystem
	Holder     MachineID
}

// DiskFile is what a disk's file shows of it: its size and the time it was
// last written. A write through a guest changes the latter, and a give or a take
// does not.
type DiskFile struct {
	SizeBytes uint64
	ModTime   time.Time
}

// Disk is the conversation with the node's disk files. Which Machine holds a
// disk is the inside's rule and not this port's.
type Disk interface {
	// Locate returns the path of a disk the node holds, or ErrDiskAbsent.
	Locate(ctx context.Context, disk DiskID) (path string, err error)
	// CreateRoot creates a Machine's root disk at the given size, formatted,
	// and returns its identifier and filesystem UUID, or ErrDiskExists.
	CreateRoot(ctx context.Context, owner DiskOwner, sizeBytes uint64) (DiskID, string, error)
	// CreateRootFrom creates a Machine's root disk as a copy of the disk file
	// at source, owned as CreateRoot's is, and returns its identifier, or ErrDiskExists.
	CreateRootFrom(ctx context.Context, owner DiskOwner, source string) (DiskID, error)
	// Create makes a disk of the entry's size, formatted ext4 as a root disk is
	// when the entry's filesystem is ext4 and left unformatted when it is none,
	// owned by micad's own user, and records its request ID and filesystem with
	// it, all or nothing. It returns ErrDiskExists for an identifier a disk file has, and
	// ErrDiskInvalid for one that cannot name a file; on any other error no disk
	// is left.
	Create(ctx context.Context, entry DiskEntry) error
	// CreateFrom makes the disk of the entry as a copy of the disk file at
	// source, which a disk snapshot holds: the file is duplicated, by reflink where
	// the file system has one, and grown to the entry's size, which is at least
	// the source's. It records the entry's request ID, filesystem and
	// FromSnapshot, all or nothing, owned as Create's disk is. It returns
	// ErrDiskExists for an identifier a disk file has, and ErrDiskInvalid for one
	// that cannot name a file or a size below the source's; on any other error no
	// disk is left.
	CreateFrom(ctx context.Context, entry DiskEntry, source string) error
	// CreateWithContents makes the disk of the entry as Create does with no
	// filesystem, holding contents from offset 0, which are at most the entry's
	// size and synced before the disk is published. It records the entry's
	// ContentsDigest, all or nothing. It returns ErrDiskExists and ErrDiskInvalid
	// as Create does, and ErrDiskInvalid for contents longer than the size.
	CreateWithContents(ctx context.Context, entry DiskEntry, contents []byte) error
	// CreateFromExtents makes the disk of the entry, whose ContentsDigest is
	// not known yet, from the extents: runs of bytes in ascending order, with
	// zeros wherever none lies, written sparse where the file system allows. When
	// the extents have ended (Next returned io.EOF) the SHA-256 of the bytes as a
	// reader sees them must be the extents' Digest, and the disk is published,
	// synced and recorded as Create's is, with that digest as its
	// ContentsDigest, all or nothing: a mismatch, which is ErrDiskStreamMismatch,
	// or an error of the extents, or the end of ctx, leaves no disk. The context
	// is checked while the zeros between the extents are hashed. It returns the
	// digest it verified, with ErrDiskExists and ErrDiskInvalid as Create does;
	// ErrDiskExists comes after the bytes were verified, so the caller may
	// compare the digest with the existing disk's.
	CreateFromExtents(ctx context.Context, entry DiskEntry, extents DiskExtents) (digest string, err error)
	// ReadExtents calls emit with the runs of bytes of the disk file at path, a
	// disk's or a disk snapshot's, in ascending order and leaving out holes and
	// blocks of zeros, and returns the SHA-256, in hex, of the file as a reader
	// sees it. It never changes the file. An error of emit ends it.
	ReadExtents(ctx context.Context, path string, emit func(offset uint64, data []byte) error) (sha256 string, err error)
	// Get returns the disk the node holds, or ErrDiskAbsent.
	Get(ctx context.Context, disk DiskID) (DiskEntry, error)
	// List returns every disk the node holds, root disks included, ordered by
	// identifier.
	List(ctx context.Context) ([]DiskEntry, error)
	// Stat returns the size and modification time of the disk's file, or
	// ErrDiskAbsent.
	Stat(ctx context.Context, disk DiskID) (DiskFile, error)
	// Give makes the disk file owned by the owner's user, so the VMM of the
	// Machine that holds the disk can open it, or returns ErrDiskAbsent.
	Give(ctx context.Context, disk DiskID, owner DiskOwner) error
	// Reclaim makes the disk file owned by micad's own user again, or returns
	// ErrDiskAbsent.
	Reclaim(ctx context.Context, disk DiskID) error
	// Grow makes the disk's file sizeBytes long, keeping its contents, its
	// ownership and what it records, and returns once the new size is durable.
	// A size equal to the file's changes nothing; a smaller one is
	// ErrDiskInvalid and leaves the file as it is. It does not touch the
	// filesystem inside the file (ADR 0053). An absent disk is ErrDiskAbsent.
	Grow(ctx context.Context, disk DiskID, sizeBytes uint64) error
	// Remove deletes a disk file and returns once its absence is durable.
	// Removing an absent disk succeeds.
	Remove(ctx context.Context, disk DiskID) error
}

package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Disk is an in-memory machine.Disk. Its steps are "locate", "create-root",
// "create-root-from", "create", "create-with-contents", "create-from", "create-from-extents", "read-extents", "get", "list", "stat", "grow", "give", "reclaim" and "remove".
type Disk struct {
	Failures

	mu    sync.Mutex
	disks map[machine.DiskID]uint64
	// written is the modification time of each disk's file, which Write moves.
	written map[machine.DiskID]time.Time
	owner   map[machine.DiskID]machine.DiskOwner
	source  map[machine.DiskID]string
	// request is the request ID of each disk Create made.
	request map[machine.DiskID]machine.RequestID
	// filesystem is the filesystem of each disk Create made; a disk with none
	// recorded is ext4.
	filesystem map[machine.DiskID]machine.Filesystem
	// from is the disk snapshot of each disk CreateFrom made.
	from map[machine.DiskID]machine.DiskSnapshotID
	// contents is the digest of what each disk CreateWithContents made holds.
	contents map[machine.DiskID]string
	// files is each file by path: what Fill put there and what
	// CreateWithContents and CreateFromExtents laid there.
	files map[string]*file
}

// file is a disk's or a disk snapshot's file as the Disk holds it, sparse: the
// runs of bytes laid in it, in ascending order, and its size, the bytes outside
// the runs being zero. A disk of many gigabytes takes the memory of what was
// written to it, not of its size.
type file struct {
	extents []extent
	size    uint64
}

// extent is a run of a file's bytes at its offset.
type extent struct {
	offset uint64
	data   []byte
}

// zeros is the zero bytes a digest takes for a file's runs of zeros, a block at
// a time.
var zeros [64 << 10]byte

// digest answers the SHA-256, in hex, of the file's whole size, its runs of
// zeros included.
func (f *file) digest() string {
	h := sha256.New()
	var at uint64
	for _, e := range f.extents {
		hashZeros(h, e.offset-at)
		h.Write(e.data)
		at = e.offset + uint64(len(e.data))
	}
	if f.size > at {
		hashZeros(h, f.size-at)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashZeros(h hash.Hash, n uint64) {
	for n > 0 {
		k := min(n, uint64(len(zeros)))
		h.Write(zeros[:k])
		n -= k
	}
}

// NewDisk returns a Disk that holds no disk.
func NewDisk() *Disk {
	return &Disk{disks: make(map[machine.DiskID]uint64), written: make(map[machine.DiskID]time.Time), owner: make(map[machine.DiskID]machine.DiskOwner), source: make(map[machine.DiskID]string), request: make(map[machine.DiskID]machine.RequestID), filesystem: make(map[machine.DiskID]machine.Filesystem), from: make(map[machine.DiskID]machine.DiskSnapshotID), contents: make(map[machine.DiskID]string), files: make(map[string]*file)}
}

// Provide makes the node hold a disk, as how one comes to exist is not the
// lifecycle's concern.
func (d *Disk) Provide(disk machine.DiskID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.disks[disk] = 0
}

// Write stands for a guest writing to the disk's file: its modification time
// moves on, and its size becomes size.
func (d *Disk) Write(disk machine.DiskID, size uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.disks[disk] = size
	d.written[disk] = d.written[disk].Add(time.Second)
}

// Resize changes the size of the disk's file and leaves its modification time,
// as a file whose clock a writer set back would.
func (d *Disk) Resize(disk machine.DiskID, size uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.disks[disk] = size
}

// Stat implements machine.Disk.
func (d *Disk) Stat(_ context.Context, disk machine.DiskID) (machine.DiskFile, error) {
	if err := d.Enter("stat"); err != nil {
		return machine.DiskFile{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	size, held := d.disks[disk]
	if !held {
		return machine.DiskFile{}, machine.ErrDiskAbsent
	}
	return machine.DiskFile{SizeBytes: size, ModTime: d.written[disk]}, nil
}

// Locate implements machine.Disk.
func (d *Disk) Locate(_ context.Context, disk machine.DiskID) (string, error) {
	if err := d.Enter("locate"); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.disks[disk]; !ok {
		return "", machine.ErrDiskAbsent
	}
	return "/disks/" + string(disk), nil
}

// CreateRoot implements machine.Disk.
func (d *Disk) CreateRoot(_ context.Context, owner machine.DiskOwner, sizeBytes uint64) (machine.DiskID, string, error) {
	if err := d.Enter("create-root"); err != nil {
		return "", "", err
	}
	disk := machine.RootDiskID(owner.ID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[disk]; held {
		return "", "", machine.ErrDiskExists
	}
	d.disks[disk] = sizeBytes
	d.owner[disk] = owner
	return disk, "ext4-uuid-of-" + string(disk), nil
}

// CreateRootFrom implements machine.Disk.
func (d *Disk) CreateRootFrom(_ context.Context, owner machine.DiskOwner, source string) (machine.DiskID, error) {
	if err := d.Enter("create-root-from"); err != nil {
		return "", err
	}
	disk := machine.RootDiskID(owner.ID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[disk]; held {
		return "", machine.ErrDiskExists
	}
	d.disks[disk] = 0
	d.owner[disk] = owner
	d.source[disk] = source
	return disk, nil
}

// Create implements machine.Disk.
func (d *Disk) Create(_ context.Context, entry machine.DiskEntry) error {
	if err := d.Enter("create"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[entry.ID]; held {
		return machine.ErrDiskExists
	}
	d.disks[entry.ID] = entry.SizeBytes
	d.request[entry.ID] = entry.Request
	d.filesystem[entry.ID] = entry.Filesystem
	return nil
}

// CreateWithContents implements machine.Disk: the disk is the entry's size and
// records the digest of the contents.
func (d *Disk) CreateWithContents(_ context.Context, entry machine.DiskEntry, contents []byte) error {
	if err := d.Enter("create-with-contents"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[entry.ID]; held {
		return machine.ErrDiskExists
	}
	d.disks[entry.ID] = entry.SizeBytes
	d.request[entry.ID] = entry.Request
	d.filesystem[entry.ID] = entry.Filesystem
	d.contents[entry.ID] = machine.ContentsDigest(contents)
	f := &file{size: entry.SizeBytes}
	if len(contents) > 0 {
		f.extents = []extent{{data: bytes.Clone(contents)}}
	}
	d.files["/disks/"+string(entry.ID)] = f
	return nil
}

// CreateFrom implements machine.Disk: the disk is the entry's size, and the path
// it was copied from is what Source reports.
func (d *Disk) CreateFrom(_ context.Context, entry machine.DiskEntry, source string) error {
	if err := d.Enter("create-from"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[entry.ID]; held {
		return machine.ErrDiskExists
	}
	d.disks[entry.ID] = entry.SizeBytes
	d.request[entry.ID] = entry.Request
	d.filesystem[entry.ID] = entry.Filesystem
	d.from[entry.ID] = entry.FromSnapshot
	d.source[entry.ID] = source
	return nil
}

// Fill makes the file at path hold data, which ReadExtents reads and the Disk
// does not otherwise keep: a Disk holds sizes, and this is what a test says the
// bytes of one file are.
func (d *Disk) Fill(path string, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[path] = &file{extents: []extent{{data: bytes.Clone(data)}}, size: uint64(len(data))}
}

// ReadAt returns the n bytes of the file at path from offset, as Fill, CreateWithContents and
// CreateFromExtents set it, fewer where the file ends first; it takes the memory of n, not of the
// file's size.
func (d *Disk) ReadAt(path string, offset, n uint64) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok || offset >= f.size {
		return nil
	}
	end := offset + min(n, f.size-offset)
	out := make([]byte, end-offset)
	for _, e := range f.extents {
		lo, hi := max(e.offset, offset), min(e.offset+uint64(len(e.data)), end)
		if lo < hi {
			copy(out[lo-offset:], e.data[lo-e.offset:hi-e.offset])
		}
	}
	return out
}

// CreateFromExtents implements machine.Disk: the extents are laid in a file of
// the entry's size, and the disk is made only when the SHA-256 of that file is
// the extents' Digest. It returns the digest, also when the disk exists.
func (d *Disk) CreateFromExtents(ctx context.Context, entry machine.DiskEntry, extents machine.DiskExtents) (string, error) {
	if err := d.Enter("create-from-extents"); err != nil {
		return "", err
	}
	f := &file{size: entry.SizeBytes}
	var next uint64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		offset, chunk, err := extents.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if offset < next || offset+uint64(len(chunk)) > entry.SizeBytes {
			return "", machine.ErrDiskStreamMismatch
		}
		if len(chunk) > 0 {
			f.extents = append(f.extents, extent{offset: offset, data: bytes.Clone(chunk)})
		}
		next = offset + uint64(len(chunk))
	}
	digest := f.digest()
	if digest != extents.Digest() {
		return "", machine.ErrDiskStreamMismatch
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[entry.ID]; held {
		return digest, machine.ErrDiskExists
	}
	d.disks[entry.ID] = entry.SizeBytes
	d.request[entry.ID] = entry.Request
	d.filesystem[entry.ID] = entry.Filesystem
	d.contents[entry.ID] = digest
	d.files["/disks/"+string(entry.ID)] = f
	return digest, nil
}

// ReadExtents implements machine.Disk: the file's runs of bytes as they were
// laid, its runs of zeros between and after them left out, as the port leaves
// them out, and the digest of its whole size; a path nothing was laid at holds
// nothing.
func (d *Disk) ReadExtents(_ context.Context, path string, emit func(uint64, []byte) error) (string, error) {
	if err := d.Enter("read-extents"); err != nil {
		return "", err
	}
	d.mu.Lock()
	f, ok := d.files[path]
	d.mu.Unlock()
	if !ok {
		f = &file{}
	}
	for _, e := range f.extents {
		if err := emit(e.offset, e.data); err != nil {
			return "", err
		}
	}
	return f.digest(), nil
}

// Get implements machine.Disk.
func (d *Disk) Get(_ context.Context, disk machine.DiskID) (machine.DiskEntry, error) {
	if err := d.Enter("get"); err != nil {
		return machine.DiskEntry{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	size, held := d.disks[disk]
	if !held {
		return machine.DiskEntry{}, machine.ErrDiskAbsent
	}
	return d.entry(disk, size), nil
}

// List implements machine.Disk.
func (d *Disk) List(_ context.Context) ([]machine.DiskEntry, error) {
	if err := d.Enter("list"); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]machine.DiskEntry, 0, len(d.disks))
	for disk, size := range d.disks {
		out = append(out, d.entry(disk, size))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// entry returns the disk as Get reports it; d.mu is held.
func (d *Disk) entry(disk machine.DiskID, size uint64) machine.DiskEntry {
	fs := d.filesystem[disk]
	if fs == "" {
		fs = machine.FilesystemExt4
	}
	return machine.DiskEntry{ID: disk, Request: d.request[disk], SizeBytes: size, Filesystem: fs, FromSnapshot: d.from[disk], ContentsDigest: d.contents[disk]}
}

// Grow implements machine.Disk: the size changes, as a growth through a file
// does, and a smaller size is machine.ErrDiskInvalid.
func (d *Disk) Grow(_ context.Context, disk machine.DiskID, sizeBytes uint64) error {
	if err := d.Enter("grow"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	size, held := d.disks[disk]
	switch {
	case !held:
		return machine.ErrDiskAbsent
	case sizeBytes < size:
		return machine.ErrDiskInvalid
	}
	d.disks[disk] = sizeBytes
	return nil
}

// Give implements machine.Disk.
func (d *Disk) Give(_ context.Context, disk machine.DiskID, owner machine.DiskOwner) error {
	if err := d.Enter("give"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[disk]; !held {
		return machine.ErrDiskAbsent
	}
	d.owner[disk] = owner
	return nil
}

// Reclaim implements machine.Disk.
func (d *Disk) Reclaim(_ context.Context, disk machine.DiskID) error {
	if err := d.Enter("reclaim"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.disks[disk]; !held {
		return machine.ErrDiskAbsent
	}
	delete(d.owner, disk)
	return nil
}

// Source returns the file a root disk made by CreateRootFrom was copied from.
func (d *Disk) Source(disk machine.DiskID) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.source[disk]
	return s, ok
}

// Remove implements machine.Disk.
func (d *Disk) Remove(ctx context.Context, disk machine.DiskID) error {
	if err := d.Enter("remove"); err != nil {
		return err
	}
	// A removal whose context has ended by the time it is made removes nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.disks, disk)
	delete(d.owner, disk)
	delete(d.source, disk)
	delete(d.request, disk)
	delete(d.from, disk)
	delete(d.contents, disk)
	delete(d.written, disk)
	delete(d.files, "/disks/"+string(disk))
	d.mu.Unlock()
	return nil
}

// Holds reports whether the node holds the disk, and its size if it was made
// by CreateRoot.
func (d *Disk) Holds(disk machine.DiskID) (size uint64, held bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	size, held = d.disks[disk]
	return size, held
}

// Owner reports the DiskOwner of a disk a Machine owns, as CreateRoot or Give
// made it, and false for a disk micad owns.
func (d *Disk) Owner(disk machine.DiskID) (machine.DiskOwner, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, ok := d.owner[disk]
	return o, ok
}

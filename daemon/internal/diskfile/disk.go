// Package diskfile implements machine.Disk over a directory on the host
// filesystem: sparse raw files formatted ext4 by mkfs.ext4, never mounted.
package diskfile

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/sparsecopy"
)

var _ machine.Disk = (*Disk)(nil)

// ErrBadMKFS is returned when mkfs.ext4 is not available or fails its
// version check.
var ErrBadMKFS = errors.New("mkfs.ext4 not available")

// tempPrefix starts the name of a file a disk is built in before it is
// published. No disk has such a name, so no unfinished file is listed.
const tempPrefix = machine.TempDiskPrefix

// requestAttr is the extended attribute that holds the request ID of the call
// that made a disk, so the disk and its record are published together.
const requestAttr = "user.mica.request"

// filesystemAttr is the extended attribute that holds a disk's filesystem, none
// or ext4. A file without it is ext4: every disk was formatted before it
// existed (ADR 0053).
const filesystemAttr = "user.mica.filesystem"

// Disk is a machine.Disk that writes sparse ext4 disks into a directory.
type Disk struct {
	dir  string
	mkfs string
}

// NewDisk returns a Disk that creates disks under dir, formatted by the
// mkfs.ext4 binary at mkfs. It verifies mkfs.ext4 -V before returning; a
// failure returns ErrBadMKFS.
func NewDisk(dir, mkfs string) (*Disk, error) {
	if err := checkMKFS(mkfs); err != nil {
		return nil, err
	}
	if err := removeTemporaries(dir); err != nil {
		return nil, err
	}
	return &Disk{dir: dir, mkfs: mkfs}, nil
}

// removeTemporaries removes the files a call that did not finish left in dir
// under the temporary prefix: none is a disk, and only the adapter writes the
// directory, so none is in use when it is opened. A directory that is not there
// has none.
func removeTemporaries(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("list %s: %w", dir, err)
	}
	removed := false
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("remove the unfinished %s: %w", e.Name(), err)
		}
		removed = true
	}
	if removed {
		return syncDir(dir)
	}
	return nil
}

// CheckMKFS runs mkfs.ext4 -V and returns ErrBadMKFS if it fails. It makes no
// file and no directory.
func CheckMKFS(path string) error { return checkMKFS(path) }

// checkMKFS runs mkfs.ext4 -V and returns ErrBadMKFS if it fails.
func checkMKFS(path string) error {
	cmd := exec.Command(path, "-V")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s: %v: %s", ErrBadMKFS, path, err, out)
	}
	return nil
}

// CreateRoot creates a sparse raw file in the directory, formats it ext4 with
// a random UUID, and chowns it to the owner. It returns the disk ID and
// filesystem UUID. On any failure the temporary file is removed.
func (d *Disk) CreateRoot(_ context.Context, owner machine.DiskOwner, sizeBytes uint64) (machine.DiskID, string, error) {
	uuid, err := randomUUID()
	if err != nil {
		return "", "", fmt.Errorf("generate uuid: %w", err)
	}
	name := string(machine.RootDiskID(owner.ID))
	if !validDiskName(name) {
		return "", "", fmt.Errorf("invalid disk name %q: must not contain / and must not be . or ..", name)
	}
	tmp, err := os.CreateTemp(d.dir, tempPrefix+"*")
	if err != nil {
		return "", "", fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()

	if err := tmp.Truncate(int64(sizeBytes)); err != nil {
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("set size: %w", err)
	}

	if err := runMKFS(d.mkfs, tmpName, uuid, owner.ProjectQuota); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("format: %w", err)
	}

	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("close temp: %w", err)
	}

	if err := os.Chown(tmpName, int(owner.UID), int(owner.GID)); err != nil {
		_ = os.Remove(tmpName)
		return "", "", fmt.Errorf("chown: %w", err)
	}

	if err := d.publish(tmpName, name); err != nil {
		return "", "", err
	}

	return machine.DiskID(name), uuid, nil
}

// CreateRootFrom creates a root disk that is a sparse copy of the regular file
// at source, chowns it to the owner and returns the disk ID. The copy is made
// under a temporary name, synced, and published by rename; on any failure
// nothing is left in the directory.
func (d *Disk) CreateRootFrom(ctx context.Context, owner machine.DiskOwner, source string) (machine.DiskID, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name := string(machine.RootDiskID(owner.ID))
	if !validDiskName(name) {
		return "", fmt.Errorf("invalid disk name %q: must not contain / and must not be . or ..", name)
	}
	src, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("open source: %w", err)
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", fmt.Errorf("stat source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("source %s is not a regular file", source)
	}
	tmp, err := os.CreateTemp(d.dir, tempPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	fail := func(what string, err error) (machine.DiskID, error) {
		return "", errors.Join(fmt.Errorf("%s: %w", what, err), tmp.Close(), os.Remove(tmpName))
	}

	if err := sparsecopy.Copy(tmp, src); err != nil {
		return fail("copy", err)
	}
	if err := tmp.Chown(int(owner.UID), int(owner.GID)); err != nil {
		return fail("chown", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("sync", err)
	}
	if err := tmp.Close(); err != nil {
		return "", errors.Join(fmt.Errorf("close temp: %w", err), os.Remove(tmpName))
	}
	if err := d.publish(tmpName, name); err != nil {
		return "", err
	}
	if err := syncDir(d.dir); err != nil {
		return "", errors.Join(fmt.Errorf("sync directory: %w", err), os.Remove(filepath.Join(d.dir, name)))
	}
	return machine.DiskID(name), nil
}

// publish makes the staged file the disk of the given name, without replacing
// a disk that has the name: it returns machine.ErrDiskExists for one. The
// staged file is gone after it.
func (d *Disk) publish(staged, name string) error {
	err := os.Link(staged, filepath.Join(d.dir, name))
	_ = os.Remove(staged)
	switch {
	case errors.Is(err, os.ErrExist):
		return machine.ErrDiskExists
	case err != nil:
		return fmt.Errorf("publish: %w", err)
	}
	return nil
}

// Create makes a sparse raw file of the entry's size in the directory,
// formats it ext4 with a random UUID, records the request ID in an extended
// attribute and publishes it, syncing the directory. On any failure nothing is
// left in the directory.
func (d *Disk) Create(ctx context.Context, entry machine.DiskEntry) error {
	return d.create(ctx, entry, nil)
}

// CreateFromExtents is Create for a disk whose bytes the extents are: the
// file is cut to the entry's size, the extents are written as they come, with
// the blocks of zeros left as holes, and the SHA-256 of the whole is compared
// with the entry's ContentsDigest before the file is published. The bytes
// carry the filesystem, so nothing is formatted.
func (d *Disk) CreateFromExtents(ctx context.Context, entry machine.DiskEntry, extents machine.DiskExtents) (string, error) {
	var verified string
	err := d.create(ctx, entry, func(tmp *os.File) (string, error) {
		digest, err := fillFromExtents(ctx, tmp, entry, extents)
		verified = digest
		return digest, err
	})
	return verified, err
}

// CreateWithContents is Create for a disk with no filesystem that holds
// contents from offset 0, written and synced before the disk is published, with
// the entry's ContentsDigest recorded beside the request.
func (d *Disk) CreateWithContents(ctx context.Context, entry machine.DiskEntry, contents []byte) error {
	switch {
	case entry.Filesystem != machine.FilesystemNone:
		return fmt.Errorf("%w: contents go on a disk with no filesystem, not %q", machine.ErrDiskInvalid, entry.Filesystem)
	case uint64(len(contents)) > entry.SizeBytes:
		return fmt.Errorf("%w: %d bytes of contents do not fit in %d", machine.ErrDiskInvalid, len(contents), entry.SizeBytes)
	}
	return d.create(ctx, entry, func(tmp *os.File) (string, error) {
		_, err := tmp.WriteAt(contents, 0)
		return entry.ContentsDigest, err
	})
}

// create makes the disk of the entry in a temporary file and publishes it. A
// fill, when there is one, puts the disk's bytes in the file in place of a
// format and returns their SHA-256, which is recorded with them.
func (d *Disk) create(ctx context.Context, entry machine.DiskEntry, fill func(*os.File) (string, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validDiskID(entry.ID) {
		return fmt.Errorf("%w: %q must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", machine.ErrDiskInvalid, entry.ID, tempPrefix)
	}
	if entry.SizeBytes > math.MaxInt64 {
		return fmt.Errorf("%w: the size %d is too large", machine.ErrDiskInvalid, entry.SizeBytes)
	}
	fs := entry.Filesystem
	if fs == "" {
		fs = machine.FilesystemExt4
	}
	if fs != machine.FilesystemNone && fs != machine.FilesystemExt4 {
		return fmt.Errorf("%w: filesystem %q is neither none nor ext4", machine.ErrDiskInvalid, fs)
	}
	uuid, err := randomUUID()
	if err != nil {
		return fmt.Errorf("generate uuid: %w", err)
	}
	tmp, err := os.CreateTemp(d.dir, tempPrefix+"*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	fail := func(what string, err error) error {
		return errors.Join(fmt.Errorf("%s: %w", what, err), tmp.Close(), os.Remove(tmpName))
	}
	if err := tmp.Truncate(int64(entry.SizeBytes)); err != nil {
		return fail("set size", err)
	}
	if fs == machine.FilesystemExt4 && fill == nil {
		if err := runMKFS(d.mkfs, tmpName, uuid, false); err != nil {
			return fail("format", err)
		}
	}
	if fill != nil {
		digest, err := fill(tmp)
		if err != nil {
			return fail("write the contents", err)
		}
		if err := unix.Fsetxattr(int(tmp.Fd()), contentsAttr, []byte(digest), 0); err != nil {
			return fail("record the contents", err)
		}
	}
	if err := unix.Fsetxattr(int(tmp.Fd()), requestAttr, []byte(entry.Request), 0); err != nil {
		return fail("record the request", err)
	}
	if err := unix.Fsetxattr(int(tmp.Fd()), filesystemAttr, []byte(fs), 0); err != nil {
		return fail("record the filesystem", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("sync", err)
	}
	if err := tmp.Close(); err != nil {
		return errors.Join(fmt.Errorf("close temp: %w", err), os.Remove(tmpName))
	}
	if err := d.publish(tmpName, string(entry.ID)); err != nil {
		return err
	}
	if err := syncDir(d.dir); err != nil {
		return errors.Join(fmt.Errorf("sync directory: %w", err), os.Remove(filepath.Join(d.dir, string(entry.ID))))
	}
	return nil
}

// Get returns the disk named by the identifier, or machine.ErrDiskAbsent.
func (d *Disk) Get(_ context.Context, disk machine.DiskID) (machine.DiskEntry, error) {
	if !validDiskID(disk) {
		return machine.DiskEntry{}, fmt.Errorf("%w: %q must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", machine.ErrDiskInvalid, disk, tempPrefix)
	}
	path := filepath.Join(d.dir, string(disk))
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return machine.DiskEntry{}, machine.ErrDiskAbsent
	case err != nil:
		return machine.DiskEntry{}, err
	case !info.Mode().IsRegular():
		return machine.DiskEntry{}, machine.ErrDiskAbsent
	}
	request, err := readRequest(path)
	if err != nil {
		return machine.DiskEntry{}, err
	}
	fs, err := readFilesystem(path)
	if err != nil {
		return machine.DiskEntry{}, err
	}
	from, err := readFromSnapshot(path)
	if err != nil {
		return machine.DiskEntry{}, err
	}
	digest, err := readContentsDigest(path)
	if err != nil {
		return machine.DiskEntry{}, err
	}
	return machine.DiskEntry{ID: disk, Request: request, SizeBytes: uint64(info.Size()), Filesystem: fs, FromSnapshot: from, ContentsDigest: digest}, nil
}

// readFilesystem returns the filesystem recorded on the disk file, ext4 for a
// file that has none.
func readFilesystem(path string) (machine.Filesystem, error) {
	buf := make([]byte, 16)
	n, err := unix.Getxattr(path, filesystemAttr, buf)
	switch {
	case errors.Is(err, unix.ENODATA):
		return machine.FilesystemExt4, nil
	case err != nil:
		return "", fmt.Errorf("read the filesystem of %s: %w", path, err)
	}
	return machine.Filesystem(buf[:n]), nil
}

// Stat returns the size and modification time of the disk's file.
func (d *Disk) Stat(_ context.Context, disk machine.DiskID) (machine.DiskFile, error) {
	if !validDiskID(disk) {
		return machine.DiskFile{}, fmt.Errorf("invalid disk ID %q: must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", disk, tempPrefix)
	}
	info, err := os.Lstat(filepath.Join(d.dir, string(disk)))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return machine.DiskFile{}, machine.ErrDiskAbsent
	case err != nil:
		return machine.DiskFile{}, err
	case !info.Mode().IsRegular():
		return machine.DiskFile{}, machine.ErrDiskAbsent
	}
	return machine.DiskFile{SizeBytes: uint64(info.Size()), ModTime: info.ModTime()}, nil
}

// readRequest returns the request ID recorded on the disk file, empty for a
// disk that has none, as a root disk.
func readRequest(path string) (machine.RequestID, error) {
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(path, requestAttr, buf)
	switch {
	case errors.Is(err, unix.ENODATA):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the request of %s: %w", path, err)
	}
	return machine.RequestID(buf[:n]), nil
}

// List returns every regular file of the directory as a disk, ordered by
// identifier.
func (d *Disk) List(ctx context.Context) ([]machine.DiskEntry, error) {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return nil, fmt.Errorf("read the disk directory: %w", err)
	}
	var out []machine.DiskEntry
	for _, e := range entries {
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		switch entry, err := d.Get(ctx, machine.DiskID(e.Name())); {
		case err == nil:
			out = append(out, entry)
		case errors.Is(err, machine.ErrDiskAbsent):
			// Removed since the directory was read.
		default:
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// syncDir fsyncs the directory at path, making a rename in it durable.
func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// validDiskName checks that name is safe as a path element: no /, not . or ..
func validDiskName(name string) bool {
	if name == "." || name == ".." {
		return false
	}
	return !bytes.ContainsRune([]byte(name), '/')
}

// validDiskID checks that disk is safe to use in a path under a directory,
// by the rule the node states for every disk identifier.
func validDiskID(id machine.DiskID) bool {
	return machine.ValidDiskID(id)
}

// randomUUID generates a random v4 UUID, returning an error on read failure.
func randomUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 1
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// runMKFS runs mkfs.ext4 on the file at path with the given UUID, with project
// quotas when quota is set (a Pod-form Machine's root disk, ADR 0193).
func runMKFS(mkfs, path, uuid string, quota bool) error {
	args := []string{"-q", "-F", "-U", uuid}
	if quota {
		args = append(args, "-O", "project,quota", "-E", "quotatype=prjquota")
	}
	cmd := exec.Command(mkfs, append(args, path)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.ext4 %s: %w, output: %s", path, err, string(out))
	}
	return nil
}

// Locate returns the path of a disk the node holds, or ErrDiskAbsent.
// Invalid DiskID is refused and never touches the filesystem.
func (d *Disk) Locate(_ context.Context, disk machine.DiskID) (string, error) {
	if !validDiskID(disk) {
		return "", fmt.Errorf("invalid disk ID %q: must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", disk, tempPrefix)
	}
	path := filepath.Join(d.dir, string(disk))
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "", machine.ErrDiskAbsent
		}
		return "", err
	}
	return path, nil
}

// Give chowns the disk file to the owner's user and group.
func (d *Disk) Give(_ context.Context, disk machine.DiskID, owner machine.DiskOwner) error {
	return d.chown(disk, int(owner.UID), int(owner.GID))
}

// Reclaim chowns the disk file to the user and group micad runs as.
func (d *Disk) Reclaim(_ context.Context, disk machine.DiskID) error {
	return d.chown(disk, os.Getuid(), os.Getgid())
}

func (d *Disk) chown(disk machine.DiskID, uid, gid int) error {
	if !validDiskID(disk) {
		return fmt.Errorf("invalid disk ID %q: must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", disk, tempPrefix)
	}
	path := filepath.Join(d.dir, string(disk))
	err := os.Chown(path, uid, gid)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return machine.ErrDiskAbsent
	case err != nil:
		return fmt.Errorf("chown disk %s: %w", path, err)
	}
	return nil
}

// Grow sets the size of the disk's file with ftruncate on a descriptor opened
// without following a link, so the file keeps its owner, mode and attributes,
// and syncs it. It never shrinks a file.
func (d *Disk) Grow(ctx context.Context, disk machine.DiskID, sizeBytes uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validDiskID(disk) {
		return fmt.Errorf("%w: %q must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", machine.ErrDiskInvalid, disk, tempPrefix)
	}
	if sizeBytes > math.MaxInt64 {
		return fmt.Errorf("%w: the size %d is too large", machine.ErrDiskInvalid, sizeBytes)
	}
	path := filepath.Join(d.dir, string(disk))
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ELOOP):
		return machine.ErrDiskAbsent
	case err != nil:
		return fmt.Errorf("open disk %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	fail := func(what string, err error) error {
		return errors.Join(fmt.Errorf("%s %s: %w", what, path, err), f.Close())
	}
	info, err := f.Stat()
	if err != nil {
		return fail("stat disk", err)
	}
	if !info.Mode().IsRegular() {
		return errors.Join(machine.ErrDiskAbsent, f.Close())
	}
	switch current := uint64(info.Size()); {
	case sizeBytes < current:
		return errors.Join(fmt.Errorf("%w: %d bytes is smaller than the disk's %d", machine.ErrDiskInvalid, sizeBytes, current), f.Close())
	case sizeBytes == current:
		return f.Close()
	}
	if err := f.Truncate(int64(sizeBytes)); err != nil {
		return fail("grow disk", err)
	}
	if err := f.Sync(); err != nil {
		return fail("sync disk", err)
	}
	return f.Close()
}

// Remove deletes the disk file and syncs the directory, also for an absent
// disk, whose removal by an earlier process may not have reached the device.
// Invalid DiskID is refused. Removing an absent disk succeeds.
func (d *Disk) Remove(_ context.Context, disk machine.DiskID) error {
	if !validDiskID(disk) {
		return fmt.Errorf("invalid disk ID %q: must not be empty, ., .., start with %s, contain / or a NUL, or exceed 255 bytes", disk, tempPrefix)
	}
	path := filepath.Join(d.dir, string(disk))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove disk %s: %w", path, err)
	}
	if err := syncDir(d.dir); err != nil {
		return fmt.Errorf("sync the removal of disk %s: %w", path, err)
	}
	return nil
}

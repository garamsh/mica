// Package claimfile implements machine.Claims: one ext4 disk image in the
// filesystem of each claim the node has mounted, with a record and a lock
// beside it, never mounted on the node (ADR 0221). Another Pod may have written
// the claim, so nothing found in it is trusted: every name is opened beneath
// the claim's root, only regular files are taken, and of the image only its
// size and its filesystem's UUID are read.
package claimfile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

const (
	// volumeDir holds the three files, and newPrefix begins the name of the
	// directory they are made in.
	volumeDir = ".mica-volume"
	newPrefix = volumeDir + ".new-"
	imageName = "disk.img"
	// recordName is the disk's record, which newRecordName replaces.
	recordName    = "disk.json"
	newRecordName = recordName + ".new"
	lockName      = "lock"

	recordFormat = 1
	// maxRecord bounds how much of a record is read.
	maxRecord = 4 << 10

	// minReserve is the least of the claim left to its own filesystem's
	// metadata, minImage the smallest disk made, and alignment what a disk's
	// size is a multiple of.
	minReserve = 16 << 20
	minImage   = 8 << 20
	alignment  = 1 << 20

	// Where an ext4 superblock holds its magic number and its UUID.
	ext4MagicOffset = 1024 + 0x38
	ext4UUIDOffset  = 1024 + 0x68
	ext4Magic       = 0xEF53
)

var _ machine.Claims = (*Claims)(nil)

// Claims is a machine.Claims over the claims' mounted filesystems.
type Claims struct {
	mkfs    string
	mounted func(dir *os.File) error
}

// Option configures New.
type Option func(*Claims)

// WithoutMountCheck takes a directory nothing is mounted at for a claim's
// filesystem, for a test, which mounts nothing.
func WithoutMountCheck() Option {
	return func(c *Claims) { c.mounted = func(*os.File) error { return nil } }
}

// New returns a Claims that formats a disk with the mkfs.ext4 at mkfs.
func New(mkfs string, options ...Option) *Claims {
	c := &Claims{mkfs: mkfs, mounted: checkMounted}
	for _, o := range options {
		o(c)
	}
	return c
}

// checkMounted refuses a directory that is not the root of a mount. The kubelet
// makes the directory before it mounts the claim there, so a claim whose mount
// does not reach micad looks like an empty one on the node's own disk.
func checkMounted(dir *os.File) error {
	var st unix.Statx_t
	if err := unix.Statx(int(dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		return fmt.Errorf("examine %s: %w", dir.Name(), err)
	}
	if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return refused("nothing is mounted at %s", dir.Name())
	}
	return nil
}

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", machine.ErrClaimRefused, fmt.Sprintf(format, args...))
}

// record is disk.json.
type record struct {
	Format     int    `json:"format"`
	Disk       string `json:"disk"`
	Generation string `json:"generation"`
	// SizeBytes is the least the image is long.
	SizeBytes int64 `json:"size_bytes"`
}

// claim is a machine.Claim.
type claim struct {
	path   string
	dir    *os.Root
	lock   *os.File
	image  *os.File
	record record
}

func (c *claim) Mark() machine.ClaimMark {
	return machine.ClaimMark{Disk: c.record.Disk, Generation: c.record.Generation}
}

func (c *claim) Image() string  { return filepath.Join(c.path, volumeDir, imageName) }
func (c *claim) Lock() *os.File { return c.lock }

// Give sets the owner and the mode through the open file. It is done at every
// attach, since the kubelet sets both of every file of the claim for a Pod with
// an fsGroup.
func (c *claim) Give(user machine.User) error {
	if err := c.image.Chown(int(user.UID), int(user.GID)); err != nil {
		return err
	}
	return c.image.Chmod(0o600)
}

func (c *claim) Renew() error {
	next := c.record
	next.Generation = newGeneration()
	if err := writeRecord(c.dir, next); err != nil {
		return err
	}
	c.record = next
	return nil
}

// newGeneration draws 128 random bits, which no copy of the claim holds.
func newGeneration() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // It never fails.
	return hex.EncodeToString(b)
}

func (c *claim) Close() error {
	var errs []error
	for _, f := range []*os.File{c.image, c.lock} {
		if f != nil {
			errs = append(errs, f.Close())
		}
	}
	return errors.Join(append(errs, c.dir.Close())...)
}

// Take implements machine.Claims.
func (cs *Claims) Take(ctx context.Context, path string, capacity uint64) (machine.Claim, error) {
	root, err := cs.open(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	_, err = root.Lstat(volumeDir)
	if errors.Is(err, fs.ErrNotExist) {
		if capacity == 0 {
			return nil, machine.ErrClaimAbsent
		}
		err = cs.create(ctx, root, capacity)
	}
	if err != nil {
		return nil, err
	}
	c, err := take(root, path)
	if err != nil {
		return nil, err
	}
	if capacity > 0 {
		if err := c.grow(root, capacity); err != nil {
			return nil, errors.Join(fmt.Errorf("grow the disk: %w", err), c.Close())
		}
	}
	return c, nil
}

// Renew implements machine.Claims.
func (cs *Claims) Renew(_ context.Context, path string) (machine.ClaimMark, error) {
	root, err := cs.open(path)
	if err != nil {
		return machine.ClaimMark{}, err
	}
	defer root.Close()
	dir, err := openVolume(root)
	if err != nil {
		return machine.ClaimMark{}, err
	}
	c := &claim{path: path, dir: dir}
	defer c.Close()
	if c.record, err = readRecord(dir); err != nil {
		return machine.ClaimMark{}, err
	}
	if err := c.Renew(); err != nil {
		return machine.ClaimMark{}, err
	}
	return c.Mark(), nil
}

// open opens the claim's root, once it is seen to be mounted.
func (cs *Claims) open(path string) (*os.Root, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open the claim: %w", err)
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open the claim: %w", err), root.Close())
	}
	defer dir.Close()
	if err := cs.mounted(dir); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return root, nil
}

// openVolume opens the directory of the three files.
func openVolume(root *os.Root) (*os.Root, error) {
	info, err := root.Lstat(volumeDir)
	if err != nil {
		return nil, fmt.Errorf("open the disk's directory: %w", err)
	}
	if !info.IsDir() {
		return nil, refused("%s is not a directory", volumeDir)
	}
	return root.OpenRoot(volumeDir)
}

// openFile opens a regular file of the disk's directory. One that is missing or
// is anything else is refused: opening a pipe or a device could block or act.
func openFile(dir *os.Root, name string, flag int) (*os.File, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, refused("its disk is not whole: %s/%s is missing", volumeDir, name)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, refused("%s/%s is not a regular file", volumeDir, name)
	}
	f, err := dir.OpenFile(name, flag|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(refused("%s/%s changed while it was opened", volumeDir, name), err, f.Close())
	}
	return f, nil
}

// take locks the disk that is there and checks that it is whole.
func take(root *os.Root, path string) (_ *claim, err error) {
	dir, err := openVolume(root)
	if err != nil {
		return nil, err
	}
	c := &claim{path: path, dir: dir}
	defer func() {
		if err != nil {
			err = errors.Join(err, c.Close())
		}
	}()
	if c.lock, err = openFile(dir, lockName, os.O_RDONLY); err != nil {
		return nil, err
	}
	if err := flock(c.lock); err != nil {
		return nil, err
	}
	// Read under the lock, so it is what the last VM to have the disk left.
	if c.record, err = readRecord(dir); err != nil {
		return nil, err
	}
	if c.image, err = openFile(dir, imageName, os.O_RDWR); err != nil {
		return nil, err
	}
	info, err := c.image.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() < c.record.SizeBytes {
		return nil, refused("its disk is %d bytes long and was made %d", info.Size(), c.record.SizeBytes)
	}
	uuid, err := ext4UUID(c.image)
	if err != nil {
		return nil, err
	}
	if uuid != c.record.Disk {
		return nil, refused("its disk is %s and its record is of %s", uuid, c.record.Disk)
	}
	return c, nil
}

func flock(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return machine.ErrClaimHeld
	}
	if err != nil {
		return fmt.Errorf("lock the disk: %w", err)
	}
	return nil
}

// ext4UUID reads the UUID of the ext4 in f.
func ext4UUID(f *os.File) (string, error) {
	raw := make([]byte, ext4UUIDOffset+16-ext4MagicOffset)
	if _, err := f.ReadAt(raw, ext4MagicOffset); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read the disk: %w", err)
	}
	if int(raw[0])|int(raw[1])<<8 != ext4Magic {
		return "", refused("its disk holds no ext4")
	}
	return formatUUID(raw[ext4UUIDOffset-ext4MagicOffset:]), nil
}

func formatUUID(b []byte) string {
	h := hex.EncodeToString(b)
	return strings.Join([]string{h[:8], h[8:12], h[12:16], h[16:20], h[20:]}, "-")
}

func readRecord(dir *os.Root) (record, error) {
	f, err := openFile(dir, recordName, os.O_RDONLY)
	if err != nil {
		return record{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord))
	if err != nil {
		return record{}, fmt.Errorf("read the disk's record: %w", err)
	}
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return record{}, refused("its disk's record is not readable: %v", err)
	}
	if r.Format != recordFormat {
		return record{}, refused("its disk's record is of format %d and this node reads %d", r.Format, recordFormat)
	}
	return r, nil
}

// writeRecord replaces the record and returns once the change is on the disk.
func writeRecord(dir *os.Root, r record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// Removed first, so that what is there under the name is never opened.
	if err := dir.RemoveAll(newRecordName); err != nil {
		return fmt.Errorf("write the disk's record: %w", err)
	}
	if err := writeFile(dir, newRecordName, raw); err != nil {
		return fmt.Errorf("write the disk's record: %w", err)
	}
	if err := dir.Rename(newRecordName, recordName); err != nil {
		return fmt.Errorf("write the disk's record: %w", err)
	}
	return syncRoot(dir)
}

// writeFile makes a file that is not there and writes it out.
func writeFile(dir *os.Root, name string, content []byte) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Sync(), f.Close())
}

func syncRoot(dir *os.Root) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// room is how large a disk may be in the claim's filesystem: the smaller of the
// claim's capacity and what the filesystem has free, with what the image itself
// occupies, less what is left to the filesystem's own metadata.
func room(root *os.Root, capacity uint64, occupied int64) (int64, error) {
	dir, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil {
		return 0, fmt.Errorf("read the claim's free space: %w", err)
	}
	return imageSize(capacity, st.Bavail*uint64(st.Frsize)+uint64(occupied)), nil
}

func imageSize(capacity, space uint64) int64 {
	limit := min(capacity, space, 1<<62)
	reserve := max(limit/64, minReserve)
	if limit <= reserve {
		return 0
	}
	return int64((limit - reserve) / alignment * alignment)
}

// grow lengthens the image when the claim has grown. The guest grows the ext4.
func (c *claim) grow(root *os.Root, capacity uint64) error {
	info, err := c.image.Stat()
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(c.image.Fd()), &st); err != nil {
		return err
	}
	size, err := room(root, capacity, st.Blocks*512)
	if err != nil {
		return err
	}
	if size <= info.Size() {
		return nil
	}
	if err := c.image.Truncate(size); err != nil {
		return err
	}
	if err := c.image.Sync(); err != nil {
		return err
	}
	next := c.record
	next.SizeBytes = size
	if err := writeRecord(c.dir, next); err != nil {
		return err
	}
	c.record = next
	return nil
}

// requireEmpty refuses a lost+found with files in it: a repair of the claim's
// filesystem may have moved the disk there, which a new one would hide.
func requireEmpty(root *os.Root, name string) error {
	d, err := root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	switch _, err := d.ReadDir(1); {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return fmt.Errorf("list %s of the claim: %w", name, err)
	}
	return refused("its %s is not empty, and a repair of its filesystem may have moved a VM's disk there; put %s back at the claim's top, or empty %s", name, volumeDir, name)
}

// create makes the disk of a claim that has none, whole or not at all.
func (cs *Claims) create(ctx context.Context, root *os.Root, capacity uint64) (err error) {
	// Locked, so that no two creations on the node run in one claim and what an
	// unfinished one left is safe to remove.
	top, err := root.Open(".")
	if err != nil {
		return err
	}
	defer top.Close()
	if err := flock(top); err != nil {
		return err
	}
	if _, err := root.Lstat(volumeDir); err == nil {
		return nil // Another creation finished before the lock was taken.
	}
	entries, err := top.ReadDir(-1)
	if err != nil {
		return fmt.Errorf("list the claim: %w", err)
	}
	for _, e := range entries {
		if e.Name() == "lost+found" && e.IsDir() {
			if err := requireEmpty(root, e.Name()); err != nil {
				return err
			}
			continue
		}
		if !strings.HasPrefix(e.Name(), newPrefix) {
			return refused("it already holds other files, %q among them, and a VM keeps its files in a disk image of its own; use an empty claim", e.Name())
		}
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newPrefix) {
			if err := root.RemoveAll(e.Name()); err != nil {
				return fmt.Errorf("remove an unfinished disk: %w", err)
			}
		}
	}
	size, err := room(root, capacity, 0)
	if err != nil {
		return err
	}
	if size < minImage {
		return refused("it has no room for a disk: %d bytes would be left for it, and the least is %d", size, minImage)
	}

	uuid := make([]byte, 16)
	if _, err := rand.Read(uuid); err != nil {
		return err
	}
	uuid[6], uuid[8] = uuid[6]&0x0f|0x40, uuid[8]&0x3f|0x80
	name := newPrefix + hex.EncodeToString(uuid[:8])
	if err := root.Mkdir(name, 0o700); err != nil {
		return fmt.Errorf("make the disk: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, root.RemoveAll(name))
		}
	}()
	dir, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := cs.format(ctx, dir, formatUUID(uuid), size); err != nil {
		return err
	}
	if err := writeFile(dir, lockName, nil); err != nil {
		return fmt.Errorf("make the disk's lock: %w", err)
	}
	if err := writeRecord(dir, record{Format: recordFormat, Disk: formatUUID(uuid), Generation: newGeneration(), SizeBytes: size}); err != nil {
		return err
	}
	if err := root.Rename(name, volumeDir); err != nil {
		return fmt.Errorf("publish the disk: %w", err)
	}
	return syncRoot(root)
}

// format makes the image, a new file, and an ext4 in it. mkfs.ext4 is given the
// open file, so it writes to no other. Its root keeps no blocks back: the
// claim's users are the containers.
func (cs *Claims) format(ctx context.Context, dir *os.Root, uuid string, size int64) error {
	f, err := dir.OpenFile(imageName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("make the disk's image: %w", err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("size the disk's image: %w", err)
	}
	cmd := exec.CommandContext(ctx, cs.mkfs, "-q", "-F", "-m", "0", "-U", uuid, "/proc/self/fd/3")
	cmd.ExtraFiles = []*os.File{f}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("format the disk: %w: %s", err, out)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write the disk out: %w", err)
	}
	return nil
}

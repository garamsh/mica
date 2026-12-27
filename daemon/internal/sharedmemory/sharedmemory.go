// Package sharedmemory makes the files a Machine's guest shares with the host: one for each
// Machine, on a tmpfs of its own, which its VMM maps as a virtio-pmem device and the guest as device
// DAX (ADR 0214 item 2).
package sharedmemory

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// fileAlign is what a file's size is a multiple of, which the guest's kernel needs to map it.
const fileAlign = 16 << 20

// maxBytes bounds what one Machine shares, whatever the limit.
const maxBytes = 1 << 40

// emptyBytes is the size of a tmpfs that holds no file: one page, since zero would be no limit.
const emptyBytes = 4 << 10

// What the directory holds beside the Machines' own directories, whose names begin with no dot.
const (
	// ownerFile names the micad whose directory it is, and is locked while that micad runs.
	ownerFile = ".owner"
	// heldDir holds a mount of each tmpfs a run left while a reader still had its file.
	heldDir = ".held"
)

var _ machine.SharedMemory = (*Directory)(nil)

var (
	// ErrLimit is shared memory that would take the node over its limit.
	ErrLimit = fmt.Errorf("%w: it would be over the node's limit", machine.ErrSharedMemoryExhausted)
	// ErrNoMemory is shared memory the host has no memory left for.
	ErrNoMemory = fmt.Errorf("%w: the host has too little memory available", machine.ErrSharedMemoryExhausted)
)

// Directory is the node's directory of shared memory. It holds a directory for each Machine, which
// is the mount point of the Machine's tmpfs, is bound in the root of its VMM and holds the one file.
// The tmpfs is as large as the file, so whoever has the file, a guest that broke into its VMM too,
// can take no memory beyond it.
type Directory struct {
	root      string
	limit     uint64
	available func() (uint64, error)
	owner     *os.File
	// mu keeps two calls from both taking what is left of the limit.
	mu sync.Mutex
}

// New returns the directory at root, which it makes, for the micad that owner names. The files of all
// Machines together take at most limit bytes, and none is made that is larger than what available says
// the host has left. Everything in root is micad's to unmount and remove, so a root is refused that
// another user owns or can write to, that another micad has marked or uses, and one with no mark that
// is not empty.
func New(root, owner string, limit uint64, available func() (uint64, error)) (*Directory, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("the shared memory directory %q is not an absolute, clean path", root)
	}
	if err := os.MkdirAll(root, 0o711); err != nil {
		return nil, fmt.Errorf("make the shared memory directory: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("read the shared memory directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	if uid := info.Sys().(*syscall.Stat_t).Uid; int(uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("the shared memory directory %s has mode %v and user %d; only micad's user may own it and write to it", root, info.Mode().Perm(), uid)
	}
	mark, err := claim(root, owner)
	if err != nil {
		return nil, fmt.Errorf("the shared memory directory %s: %w", root, err)
	}
	return &Directory{root: root, limit: limit, available: available, owner: mark}, nil
}

// claim marks root as the owner's and locks it until the file it returns is closed.
func claim(root, owner string) (_ *os.File, err error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	marked := slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == ownerFile })
	if !marked && len(entries) > 0 {
		return nil, fmt.Errorf("it holds %q and no mark of micad's; name a directory that is empty or absent", entries[0].Name())
	}
	f, err := os.OpenFile(filepath.Join(root, ownerFile), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the owner's mark: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return nil, errors.New("another micad runs with it; each needs a directory of its own")
	} else if err != nil {
		return nil, fmt.Errorf("lock the owner's mark: %w", err)
	}
	was, err := io.ReadAll(f)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the owner's mark: %w", err)
	case string(was) == owner:
		return f, nil
	case len(was) > 0:
		return nil, fmt.Errorf("it is of the micad whose state_dir is %q, not %q; each needs a directory of its own", was, owner)
	case len(entries) > 1 || len(entries) == 1 && !marked:
		return nil, errors.New("its owner's mark is empty and it holds more")
	}
	if _, err := f.WriteString(owner); err != nil {
		return nil, fmt.Errorf("write the owner's mark: %w", err)
	}
	return f, nil
}

// Close lets another micad take the directory. The Machines' memory stays.
func (d *Directory) Close() error { return d.owner.Close() }

// Dir implements machine.SharedMemory. The Machine gets a tmpfs of its own, new at each call: the one
// before it may still be full, for as long as a reader holds its file, and is set aside until then. The
// VMM's root sees no mount made after its start, and the VMM's user can open what is in the directory
// and can neither add nor remove a file.
func (d *Directory) Dir(id machine.MachineID) (string, error) {
	dir, err := d.dir(id)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.Mkdir(dir, 0o711); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("make the Machine's shared memory directory: %w", err)
	}
	mounted, err := d.mounted(dir)
	if err != nil {
		return "", err
	}
	if mounted {
		if err := d.unmount(dir); err != nil {
			return "", err
		}
	}
	if err := unix.Mount("tmpfs", dir, "tmpfs", mountFlags, fmt.Sprintf("mode=0711,size=%d", emptyBytes)); err != nil {
		return "", fmt.Errorf("mount the Machine's shared memory: %w", err)
	}
	return dir, nil
}

const mountFlags = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC

func (d *Directory) dir(id machine.MachineID) (string, error) {
	s := string(id)
	if s == "" || strings.HasPrefix(s, ".") || strings.ContainsAny(s, "/\x00") {
		return "", fmt.Errorf("Machine identifier %q is not a directory name", s)
	}
	return filepath.Join(d.root, s), nil
}

// mounted says whether a Machine's directory has its tmpfs. One that is not there has none.
func (d *Directory) mounted(dir string) (bool, error) {
	var root, st unix.Stat_t
	if err := unix.Stat(d.root, &root); err != nil {
		return false, fmt.Errorf("read %s: %w", d.root, err)
	}
	if err := unix.Lstat(dir, &st); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	return st.Dev != root.Dev, nil
}

// Make implements machine.SharedMemory. The new file shares at least sizeBytes from the offset on, and
// no VMM may still have the one before it. A reader may: its memory then counts beside the new one's
// until it closes the file. The memory is taken from the host now, so a guest's write
// never finds the tmpfs full, which would end its VMM. It counts as micad's in the kernel's accounts,
// not as the Machine's.
func (d *Directory) Make(id machine.MachineID, user machine.User, sizeBytes uint64) error {
	if sizeBytes == 0 {
		return errors.New("shared memory of 0 bytes")
	}
	dir, err := d.dir(id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	mounted, err := d.mounted(dir)
	if err != nil {
		return err
	}
	if !mounted {
		return machine.ErrSharedMemoryLost
	}
	if sizeBytes > min(d.limit, maxBytes) {
		return fmt.Errorf("%w: %d bytes, of %d", ErrLimit, sizeBytes, min(d.limit, maxBytes))
	}
	total := (machine.SharedMemoryOffset + sizeBytes + fileAlign - 1) / fileAlign * fileAlign
	others, err := d.others(dir)
	if err != nil {
		return err
	}
	// Before what is there is removed, and again once it is known what a reader keeps of it.
	if others+total > d.limit {
		return fmt.Errorf("%w: %d bytes beside %d, of %d", ErrLimit, total, others, d.limit)
	}
	if err := d.remove(dir); err != nil {
		return err
	}
	_, held, err := usage(dir)
	if err != nil {
		return err
	}
	if others+held+total > d.limit {
		return fmt.Errorf("%w: %d bytes beside %d and the %d a reader still has, of %d", ErrLimit, total, others, held, d.limit)
	}
	left, err := d.available()
	if err != nil {
		return fmt.Errorf("read the memory available: %w", err)
	}
	if total > left {
		return fmt.Errorf("%w: %d bytes, of %d", ErrNoMemory, total, left)
	}
	if err := resize(dir, held+total); err != nil {
		return err
	}
	if err := write(filepath.Join(dir, machine.SharedMemoryFile), user, total); err != nil {
		return errors.Join(err, d.remove(dir))
	}
	return nil
}

// usage is what the tmpfs at dir may hold and what it holds, in bytes. Files that were removed and are
// still open count.
func usage(dir string) (size, held uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("read the size of %s: %w", dir, err)
	}
	return st.Blocks * uint64(st.Bsize), (st.Blocks - st.Bfree) * uint64(st.Bsize), nil
}

// unmount takes the tmpfs from the directory of a Machine that has no VMM. One whose file a reader
// still has is mounted aside first, where it goes on counting.
func (d *Directory) unmount(dir string) error {
	if err := d.remove(dir); err != nil {
		return err
	}
	_, held, err := usage(dir)
	if err != nil {
		return err
	}
	if held > 0 {
		aside := filepath.Join(d.root, heldDir)
		if err := os.Mkdir(aside, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("make the directory of what readers hold: %w", err)
		}
		if aside, err = os.MkdirTemp(aside, ""); err != nil {
			return fmt.Errorf("make a directory for what a reader holds: %w", err)
		}
		if err := unix.Mount(dir, aside, "", unix.MS_BIND, ""); err != nil {
			return errors.Join(fmt.Errorf("mount what a reader holds aside: %w", err), os.Remove(aside))
		}
	}
	if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount the Machine's shared memory: %w", err)
	}
	return nil
}

// aside is the memory of earlier runs that readers still have, in bytes. It unmounts what they have
// let go.
func (d *Directory) aside() (sum uint64, err error) {
	entries, err := os.ReadDir(filepath.Join(d.root, heldDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	for _, e := range entries {
		dir := filepath.Join(d.root, heldDir, e.Name())
		mounted, err := d.mounted(dir)
		if err != nil {
			return 0, err
		}
		if mounted {
			_, held, err := usage(dir)
			if err != nil {
				return 0, err
			}
			if held > 0 {
				sum += held
				continue
			}
			if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
				return 0, fmt.Errorf("unmount what a reader let go: %w", err)
			}
		}
		if err := os.Remove(dir); err != nil {
			return 0, fmt.Errorf("remove the directory of what a reader let go: %w", err)
		}
	}
	return sum, nil
}

// others is the memory that counts beside that of the Machine at dir, in bytes: for every other Machine
// what its tmpfs may hold while it has a file, which the VMM's user may write to, and what is still held
// of one that was removed; and what readers have of earlier runs.
func (d *Directory) others(dir string) (sum uint64, err error) {
	if sum, err = d.aside(); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		other := filepath.Join(d.root, e.Name())
		if other == dir || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		mounted, err := d.mounted(other)
		if err != nil {
			return 0, err
		}
		if !mounted {
			continue
		}
		size, held, err := usage(other)
		if err != nil {
			return 0, err
		}
		_, err = os.Lstat(filepath.Join(other, machine.SharedMemoryFile))
		switch {
		case err == nil:
			sum += size
		case errors.Is(err, fs.ErrNotExist):
			sum += held
		default:
			return 0, err
		}
	}
	return sum, nil
}

// resize sets how much the tmpfs at dir may hold. The kernel refuses less than it holds, which it
// does while a VMM still has a file that was removed.
func resize(dir string, bytes uint64) error {
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_REMOUNT|mountFlags, fmt.Sprintf("size=%d", bytes)); err != nil {
		return fmt.Errorf("set the size of %s to %d bytes: %w", dir, bytes, err)
	}
	return nil
}

// write makes the file at path, takes its memory and gives it to the user.
func write(path string, user machine.User, total uint64) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("make the shared memory: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := unix.Fallocate(int(f.Fd()), 0, 0, int64(total)); err != nil {
		return fmt.Errorf("take %d bytes of the host's memory: %w", total, err)
	}
	if _, err := f.WriteAt(daxHeader(total), daxHeaderAt); err != nil {
		return fmt.Errorf("write the device's header: %w", err)
	}
	if err := f.Chown(int(user.UID), int(user.GID)); err != nil {
		return fmt.Errorf("give the shared memory to the Machine's user: %w", err)
	}
	return nil
}

// Remove removes the Machine's file and keeps its directory. The memory is the host's again, and out
// of the limit, once no VMM has the file. A Machine with none succeeds.
func (d *Directory) Remove(id machine.MachineID) error {
	dir, err := d.dir(id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	mounted, err := d.mounted(dir)
	if err != nil || !mounted {
		return err
	}
	return d.remove(dir)
}

func (d *Directory) remove(dir string) error {
	if err := os.Remove(filepath.Join(dir, machine.SharedMemoryFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the shared memory: %w", err)
	}
	if err := resize(dir, emptyBytes); err != nil && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return nil
}

// Release removes the Machine's directory and what it holds, once its VMM has ended.
func (d *Directory) Release(id machine.MachineID) error {
	dir, err := d.dir(id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	mounted, err := d.mounted(dir)
	if err != nil {
		return err
	}
	if mounted {
		if err := d.unmount(dir); err != nil {
			return err
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the Machine's shared memory directory: %w", err)
	}
	return nil
}

// Open implements machine.SharedMemory.
func (d *Directory) Open(id machine.MachineID) (*os.File, error) {
	dir, err := d.dir(id)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	mounted, err := d.mounted(dir)
	if err != nil {
		return nil, err
	}
	if !mounted {
		return nil, machine.ErrSharedMemoryLost
	}
	f, err := os.OpenFile(filepath.Join(dir, machine.SharedMemoryFile), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, machine.ErrSharedMemoryLost
	}
	return f, err
}

// List implements machine.SharedMemory.
func (d *Directory) List() ([]machine.MachineID, error) {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return nil, fmt.Errorf("read the shared memory directory: %w", err)
	}
	var ids []machine.MachineID
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			ids = append(ids, machine.MachineID(e.Name()))
		}
	}
	return ids, nil
}

// Package sharedmemory makes the files a Machine's guest shares with the host: one for each
// Machine, on a tmpfs, which its VMM maps as a virtio-pmem device and the guest as device DAX
// (ADR 0214 item 2).
package sharedmemory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Offset is where the shared bytes begin in the file. The guest's kernel keeps its own header of the
// device before it, and the host reads nothing there.
const Offset = 2 << 20

// fileAlign is what a file's size is a multiple of, which the guest's kernel needs to map it.
const fileAlign = 16 << 20

// maxBytes bounds what one Machine shares.
const maxBytes = 1 << 40

// Directory is the node's directory of shared memory. It holds a directory for each Machine, which
// is bound in the root of the Machine's VMM and holds the one file.
type Directory struct {
	root string
}

// New returns the directory at root, which it makes. It refuses one that is not on a tmpfs: a guest
// writes to the file at every frame, and could make the host write each to a disk.
func New(root string) (*Directory, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("the shared memory directory %q is not an absolute, clean path", root)
	}
	if err := os.MkdirAll(root, 0o711); err != nil {
		return nil, fmt.Errorf("make the shared memory directory: %w", err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(root, &st); err != nil {
		return nil, fmt.Errorf("read the file system of %s: %w", root, err)
	}
	if st.Type != unix.TMPFS_MAGIC {
		return nil, fmt.Errorf("the shared memory directory %s is not on a tmpfs", root)
	}
	return &Directory{root: root}, nil
}

// Dir makes the Machine's directory and returns its path. The VMM's user can open what is in it and
// can neither add nor remove a file.
func (d *Directory) Dir(id machine.MachineID) (string, error) {
	dir, err := d.dir(id)
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o711); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("make the Machine's shared memory directory: %w", err)
	}
	// The mode of Mkdir is cut by the umask.
	if err := os.Chmod(dir, 0o711); err != nil {
		return "", err
	}
	return dir, nil
}

func (d *Directory) dir(id machine.MachineID) (string, error) {
	s := string(id)
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\x00") {
		return "", fmt.Errorf("Machine identifier %q is not a directory name", s)
	}
	return filepath.Join(d.root, s), nil
}

// Make gives the Machine a new, empty file that shares at least sizeBytes from Offset on, in place
// of the one it had. Its memory is taken from the host now, so a guest's write never finds the tmpfs
// full, which would end its VMM. A host without the memory is an error that leaves the old file.
func (d *Directory) Make(id machine.MachineID, user machine.User, sizeBytes uint64) (err error) {
	if sizeBytes == 0 || sizeBytes > maxBytes {
		return fmt.Errorf("%d bytes of shared memory is not 1 to %d", sizeBytes, uint64(maxBytes))
	}
	dir, err := d.Dir(id)
	if err != nil {
		return err
	}
	total := (Offset + int64(sizeBytes) + fileAlign - 1) / fileAlign * fileAlign
	next := filepath.Join(dir, machine.SharedMemoryFile+".new")
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("make the shared memory: %w", err)
	}
	defer func() {
		err = errors.Join(err, f.Close())
		if err != nil {
			_ = os.Remove(next)
		}
	}()
	if err := unix.Fallocate(int(f.Fd()), 0, 0, total); err != nil {
		return fmt.Errorf("take %d bytes of the host's memory: %w", total, err)
	}
	if _, err := f.WriteAt(daxHeader(uint64(total)), daxHeaderAt); err != nil {
		return fmt.Errorf("write the device's header: %w", err)
	}
	if err := f.Chown(int(user.UID), int(user.GID)); err != nil {
		return fmt.Errorf("give the shared memory to the Machine's user: %w", err)
	}
	return os.Rename(next, filepath.Join(dir, machine.SharedMemoryFile))
}

// Remove removes the Machine's file and keeps its directory. The memory is the host's again once no
// VMM maps it. A Machine with none succeeds.
func (d *Directory) Remove(id machine.MachineID) error {
	dir, err := d.dir(id)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, machine.SharedMemoryFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the shared memory: %w", err)
	}
	return nil
}

// Release removes the Machine's directory and what it holds.
func (d *Directory) Release(id machine.MachineID) error {
	dir, err := d.dir(id)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

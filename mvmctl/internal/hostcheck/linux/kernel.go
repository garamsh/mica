// Package linux is the running Linux kernel as hostcheck.Kernel reads it.
package linux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
)

// Kernel is the running kernel.
type Kernel struct{}

var _ hostcheck.Kernel = Kernel{}

// LandlockABI asks the kernel for its Landlock ABI. A kernel built without Landlock answers
// ENOSYS and one that has it outside the active LSM list EOPNOTSUPP; both are ABI 0.
func (Kernel) LandlockABI() (int, error) {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	switch errno {
	case 0:
		return int(v), nil
	case unix.ENOSYS, unix.EOPNOTSUPP:
		return 0, nil
	default:
		return 0, errno
	}
}

// The magic numbers statfs reports for the file systems the check names.
var fsTypes = map[int64]string{
	unix.EXT4_SUPER_MAGIC:      "ext4",
	unix.F2FS_SUPER_MAGIC:      "f2fs",
	unix.BTRFS_SUPER_MAGIC:     "btrfs",
	unix.XFS_SUPER_MAGIC:       "xfs",
	unix.TMPFS_MAGIC:           "tmpfs",
	unix.OVERLAYFS_SUPER_MAGIC: "overlayfs",
	unix.NFS_SUPER_MAGIC:       "nfs",
}

// FileSystem reads the file system of dir, or of its nearest ancestor that exists.
func (Kernel) FileSystem(dir string) (hostcheck.FileSystem, error) {
	d := filepath.Clean(dir)
	for {
		var st unix.Statfs_t
		err := unix.Statfs(d, &st)
		if err == nil {
			name, ok := fsTypes[int64(st.Type)]
			if !ok {
				name = fmt.Sprintf("the file system of magic number %#x", st.Type)
			}
			return hostcheck.FileSystem{Dir: d, Type: name}, nil
		}
		if !errors.Is(err, unix.ENOENT) || d == filepath.Dir(d) {
			return hostcheck.FileSystem{}, fmt.Errorf("statfs %s: %w", d, err)
		}
		d = filepath.Dir(d)
	}
}

// VerityEnables makes a file in dir, turns fs-verity on for it and removes it. The file system
// refusing the ioctl is false; any other failure is an error.
func (Kernel) VerityEnables(dir string) (bool, error) {
	f, err := os.CreateTemp(dir, ".mvmctl-host-check-")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	_, werr := f.WriteString("mvmctl host check\n")
	if err := errors.Join(werr, f.Close()); err != nil {
		return false, err
	}
	// The kernel refuses fs-verity while a descriptor of the file is open for writing.
	r, err := os.Open(f.Name())
	if err != nil {
		return false, err
	}
	defer r.Close()
	arg := unix.FsverityEnableArg{Version: 1, Hash_algorithm: unix.FS_VERITY_HASH_ALG_SHA256, Block_size: 4096}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, r.Fd(), unix.FS_IOC_ENABLE_VERITY, uintptr(unsafe.Pointer(&arg)))
	switch errno {
	case 0:
		return true, nil
	case unix.EOPNOTSUPP, unix.ENOTTY:
		return false, nil
	default:
		return false, fmt.Errorf("enable fs-verity on a file in %s: %w", dir, errno)
	}
}

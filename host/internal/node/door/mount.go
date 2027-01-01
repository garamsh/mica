package door

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// mounter mounts doors where the kubelet wants them.
type mounter interface {
	// mount mounts the door of id read-only as the volume v. One that is there already is left.
	mount(id string, v volume) error
	// unmount takes every mount at v away, and the directory the mount was on.
	unmount(v volume) error
}

// bindMounter mounts by file descriptors. Below its two directories, which are the node's own, it
// follows no link, so a link put in the place of any element of a path leads nowhere.
type bindMounter struct {
	// pods is the kubelet's directory of Pods, doors the directory of doors.
	pods, doors string
}

// maxMounts is how many mounts unmount takes away at one place before it gives up.
const maxMounts = 32

func (b bindMounter) mount(id string, v volume) error {
	door, err := openBelow(b.doors, id)
	if err != nil {
		return fmt.Errorf("open the door %s: %w", id, err)
	}
	defer unix.Close(door)
	dir, err := openBelow(b.pods, v.dir())
	if err != nil {
		return fmt.Errorf("open the directory of the volume %s: %w", v.Name, err)
	}
	defer unix.Close(dir)
	if err := unix.Mkdirat(dir, mountName, 0o750); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("make the target of the volume %s: %w", v.Name, err)
	}
	same, err := isMountOf(dir, door)
	if err != nil || same {
		return err
	}
	// Another mount here is one of a door that was made anew since.
	if err := unmountAll(dir); err != nil {
		return err
	}
	target, err := openAt(dir, mountName)
	if err != nil {
		return fmt.Errorf("open the target of the volume %s: %w", v.Name, err)
	}
	defer unix.Close(target)
	// The mount is made read-only before it is put anywhere, so nobody ever sees a writable one.
	tree, err := unix.OpenTree(door, "", unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("copy the mount of the door %s: %w", id, err)
	}
	defer unix.Close(tree)
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC}
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, &attr); err != nil {
		return fmt.Errorf("make the mount of the door %s read-only: %w", id, err)
	}
	if err := unix.MoveMount(tree, "", target, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
		return fmt.Errorf("mount the door %s: %w", id, err)
	}
	return nil
}

func (b bindMounter) unmount(v volume) error {
	dir, err := openBelow(b.pods, v.dir())
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the directory of the volume %s: %w", v.Name, err)
	}
	defer unix.Close(dir)
	if err := unmountAll(dir); err != nil {
		return fmt.Errorf("unmount the volume %s: %w", v.Name, err)
	}
	if err := unix.Unlinkat(dir, mountName, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove the target of the volume %s: %w", v.Name, err)
	}
	return nil
}

// openBelow opens the directory at path below the directory root, following no link of path.
func openBelow(root, path string) (int, error) {
	at, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(at)
	return openAt(at, path)
}

func openAt(dir int, path string) (int, error) {
	return unix.Openat2(dir, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
}

// isMountOf says whether the target in dir is a mount of the directory door.
func isMountOf(dir, door int) (bool, error) {
	at, mounted, err := statTarget(dir)
	if err != nil || !mounted {
		return false, err
	}
	var want unix.Statx_t
	if err := unix.Statx(door, "", unix.AT_EMPTY_PATH, unix.STATX_INO, &want); err != nil {
		return false, fmt.Errorf("stat the door: %w", err)
	}
	return at.Ino == want.Ino && at.Dev_major == want.Dev_major && at.Dev_minor == want.Dev_minor, nil
}

// statTarget answers the target in dir and whether something is mounted on it.
func statTarget(dir int) (unix.Statx_t, bool, error) {
	var at unix.Statx_t
	if err := unix.Statx(dir, mountName, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO, &at); err != nil {
		return at, false, fmt.Errorf("stat the target: %w", err)
	}
	if at.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return at, false, errors.New("the kernel does not say what is mounted: MICA needs Linux 5.12 or later here")
	}
	return at, at.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

// unmountAll takes every mount on the target in dir away.
func unmountAll(dir int) error {
	target := fmt.Sprintf("/proc/self/fd/%d/%s", dir, mountName)
	for range maxMounts {
		_, mounted, err := statTarget(dir)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil || !mounted {
			return err
		}
		if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
			return err
		}
	}
	return fmt.Errorf("more than %d mounts are on one another", maxMounts)
}

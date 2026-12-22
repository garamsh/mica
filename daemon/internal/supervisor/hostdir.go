package supervisor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

// checkHostDirectory refuses a host directory the supervisor cannot serve
// safely: a relative or unclean path, the root directory, a virtiofsd that is
// not an absolute path, a directory that is not strictly below the root the node
// allows, an owner that is root, or a socket that is not a file directly in the
// run directory.
func checkHostDirectory(req *pb.StartRequest) error {
	d := req.GetHostDirectory()
	if d == nil {
		return nil
	}
	clean := func(what, path string) error {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("the %s %q is not an absolute, clean path", what, path)
		}
		return nil
	}
	if err := clean("virtiofsd", d.GetVirtiofsd()); err != nil {
		return err
	}
	if err := clean("host directory root", d.GetRoot()); err != nil {
		return err
	}
	if err := clean("host directory", d.GetPath()); err != nil {
		return err
	}
	if err := clean("virtiofsd socket", d.GetSocket()); err != nil {
		return err
	}
	switch {
	case d.GetRoot() == "/":
		return errors.New("the host directory root is /")
	case !strings.HasPrefix(d.GetPath(), d.GetRoot()+"/"):
		return fmt.Errorf("the host directory %q is not strictly below the root %q", d.GetPath(), d.GetRoot())
	case d.GetUid() == 0 || d.GetGid() == 0:
		return errors.New("the host directory's owner must not be root (uid and gid nonzero)")
	case filepath.Dir(d.GetSocket()) != req.GetRunDir():
		return fmt.Errorf("the virtiofsd socket %q is not directly in the run directory %q", d.GetSocket(), req.GetRunDir())
	}
	return nil
}

// serveCommand is the argument that makes this binary the process that serves a
// host directory: a child of the supervisor in a mount namespace of its own,
// which mounts the directory the supervisor opened and execs virtiofsd on it.
// It is given the mount point and the virtiofsd command line as arguments, the
// listening socket as descriptor 3 and the detached clone of the directory's
// mount as descriptor 4.
const serveCommand = "serve-host-directory"

const (
	// socketFD and directoryFD are the descriptors serveCommand is given: the
	// listening socket and the detached clone of the directory's mount.
	socketFD    = 3
	directoryFD = 4
	// mountPointName is the directory in the supervisor's state directory the
	// served directory is mounted at, for virtiofsd to open by that name: the
	// state directory is the supervisor's, which the Machine's user cannot write.
	mountPointName = "hostdir"
)

// virtiofsdArgs is the command line of the virtiofsd that serves the directory
// mounted at shared on the inherited listening socket, descriptor 3 (ADR 0110).
// Every flag whose default decides what the guest can do or the host's files
// suffer is given, so that a virtiofsd release that changes a default changes
// nothing here: it sandboxes itself in namespaces whose root is the directory,
// kills itself on a system call outside its list, serves each request on the thread that reads it with no pool, caches as the guest asks, opens
// files by path and no file handle, takes no extended attribute, ACL or security
// label, and gives every guest user the owner's ids, so a write of the guest,
// root or not, lands as the owner.
func virtiofsdArgs(d *pb.HostDirectory, shared string) []string {
	owner := func(id uint32) string { return "squash-guest:0:" + strconv.FormatUint(uint64(id), 10) + ":4294967295" }
	return []string{
		"--fd=" + strconv.Itoa(socketFD),
		"--shared-dir=" + shared,
		"--sandbox=namespace",
		"--thread-pool-size=0",
		"--seccomp=kill",
		"--cache=auto",
		"--inode-file-handles=never",
		"--posix-acl=never",
		"--security-label=never",
		"--no-announce-submounts",
		"--translate-uid=" + owner(d.GetUid()),
		"--translate-gid=" + owner(d.GetGid()),
	}
}

// openBeneath opens path, which lies strictly below root, as a directory in one
// openat2 call that resolves it beneath root and follows no link: the check that
// it is inside the root and the open are the same act, so a link put in the
// path after micad resolved it makes the call fail and leads nowhere. The result
// is an O_PATH descriptor of that directory.
func openBeneath(root, path string) (*os.File, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, fmt.Errorf("the host directory %q is not strictly below the root %q", path, root)
	}
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open the host directory root %s: %w", root, err)
	}
	defer unix.Close(rootFD)
	fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open the host directory %s beneath %s without following a link: %w", path, root, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// openHostDirectory opens the directory of d beneath its root and checks the
// directory it opened, not the name: it is owned by the user and group micad
// resolved it to, which are not root.
func openHostDirectory(d *pb.HostDirectory) (*os.File, error) {
	f, err := openBeneath(d.GetRoot(), d.GetPath())
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		return nil, fmt.Errorf("stat the host directory %s: %w", d.GetPath(), err)
	}
	if st.Uid != d.GetUid() || st.Gid != d.GetGid() {
		f.Close()
		return nil, fmt.Errorf("the host directory %s is owned by %d:%d, not the %d:%d it was resolved to", d.GetPath(), st.Uid, st.Gid, d.GetUid(), d.GetGid())
	}
	return f, nil
}

// startVirtiofsd makes the socket of the directory's virtiofsd, gives it to the
// Machine's user alone, opens the directory beneath the root, and starts virtiofsd
// on it as the supervisor's child, in the cgroup of the VMM and a mount namespace
// of its own. It returns the process's id. The supervisor reaps it with its other
// children, and the namespace ends when it does (see reap). stateDir is the
// supervisor's state directory.
func startVirtiofsd(stateDir string, req *pb.StartRequest) (int, error) {
	d := req.GetHostDirectory()
	dir, err := openHostDirectory(d)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	mountPoint := filepath.Join(stateDir, mountPointName)
	if err := os.Mkdir(mountPoint, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return 0, fmt.Errorf("make the mount point of the host directory: %w", err)
	}
	if info, err := os.Lstat(mountPoint); err != nil || !info.IsDir() {
		return 0, fmt.Errorf("the mount point %s of the host directory is not a directory", mountPoint)
	}
	self, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("find the supervisor's own executable: %w", err)
	}
	cgroup, err := os.Open(req.GetCgroup())
	if err != nil {
		return 0, fmt.Errorf("open the cgroup: %w", err)
	}
	defer cgroup.Close()

	_ = os.Remove(d.GetSocket())
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: d.GetSocket(), Net: "unix"})
	if err != nil {
		return 0, fmt.Errorf("listen on the virtiofsd socket: %w", err)
	}
	// The listener is closed with the Go object, not the file: the child owns the
	// descriptor it is given, and the file stays for the VMM to connect to.
	l.SetUnlinkOnClose(false)
	defer l.Close()
	if err := os.Chown(d.GetSocket(), int(req.GetUid()), int(req.GetGid())); err != nil {
		return 0, fmt.Errorf("give the virtiofsd socket to the Machine's user: %w", err)
	}
	if err := os.Chmod(d.GetSocket(), 0o600); err != nil {
		return 0, fmt.Errorf("restrict the virtiofsd socket: %w", err)
	}
	f, err := l.File()
	if err != nil {
		return 0, fmt.Errorf("pass the virtiofsd socket: %w", err)
	}
	defer f.Close()
	tree, err := cloneDirectory(dir)
	if err != nil {
		return 0, err
	}
	defer tree.Close()
	args := append([]string{serveCommand, mountPoint, d.GetVirtiofsd()}, virtiofsdArgs(d, mountPoint)...)
	cmd := exec.Command(self, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	// Nothing of the supervisor's environment reaches virtiofsd, which serves a guest's
	// requests as the owner of files.
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{f, tree}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS, UseCgroupFD: true, CgroupFD: int(cgroup.Fd())}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start virtiofsd: %w", err)
	}
	return cmd.Process.Pid, nil
}

// cloneDirectory clones the mount of the directory dir, opened beneath the root,
// into a detached mount, with open_tree. It is done in the supervisor's mount
// namespace, the one dir was opened in: the kernel refuses (EINVAL) to clone a
// mount of another namespace, which the namespace of the serving child is, and
// lets a detached mount be attached in any. The clone is not recursive, so a
// submount of the host below the directory is not part of it.
func cloneDirectory(dir *os.File) (*os.File, error) {
	tree, err := unix.OpenTree(int(dir.Fd()), "", unix.OPEN_TREE_CLONE|unix.AT_EMPTY_PATH|unix.O_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("clone the mount of the host directory %s: %w", dir.Name(), err)
	}
	return os.NewFile(uintptr(tree), dir.Name()), nil
}

// serveMain is the process serveCommand names. In its own mount namespace, which
// shares nothing back but follows the host's unmounts, so it keeps no volume of
// a Pod that ended mounted (ADR 0221), it attaches the detached clone of the directory it was
// given as descriptor 4 (see cloneDirectory) at the mount point and execs
// virtiofsd, whose --shared-dir names that mount point: whatever virtiofsd opens
// by that name is the directory that was opened beneath the root, and what is
// mounted below it, a submount of the host, is not part of the clone, so the
// guest sees the directory without it. It returns only on a failure.
func serveMain(args []string) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "micad-supervisor: serve the host directory: "+format+"\n", a...)
		return 1
	}
	if len(args) < 3 {
		return fail("it is given the mount point, virtiofsd and its arguments")
	}
	mountPoint, virtiofsd, rest := args[0], args[1], args[2:]
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
		return fail("keep the mounts from the host: %v", err)
	}
	if err := unix.MoveMount(directoryFD, "", unix.AT_FDCWD, mountPoint, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fail("mount the directory at %s: %v", mountPoint, err)
	}
	if err := unix.Mount("", mountPoint, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return fail("restrict the mount at %s: %v", mountPoint, err)
	}
	if err := unix.Close(directoryFD); err != nil {
		return fail("close the directory: %v", err)
	}
	err := syscall.Exec(virtiofsd, append([]string{virtiofsd}, rest...), []string{})
	return fail("exec %s: %v", virtiofsd, err)
}

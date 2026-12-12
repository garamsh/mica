package supervisor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	pb "github.com/garamsh/mvmd/daemon/internal/supervisorapi/v1alpha1"
)

// checkHostDirectory refuses a host directory the supervisor cannot serve
// safely: a relative or unclean path, the root directory, a virtiofsd that is
// not an absolute path, an owner that is root, or a socket that is not a file
// directly in the run directory.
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
	if err := clean("host directory", d.GetPath()); err != nil {
		return err
	}
	if err := clean("virtiofsd socket", d.GetSocket()); err != nil {
		return err
	}
	switch {
	case d.GetPath() == "/":
		return errors.New("the host directory is /")
	case d.GetUid() == 0 || d.GetGid() == 0:
		return errors.New("the host directory's owner must not be root (uid and gid nonzero)")
	case filepath.Dir(d.GetSocket()) != req.GetRunDir():
		return fmt.Errorf("the virtiofsd socket %q is not directly in the run directory %q", d.GetSocket(), req.GetRunDir())
	}
	return nil
}

// virtiofsdArgs is the command line of the virtiofsd that serves d on the
// inherited listening socket, descriptor 3 (ADR 0108): it sandboxes itself in
// namespaces whose root is the directory, and gives every guest user the owner's
// ids, so a write of the guest, root or not, lands as the owner.
func virtiofsdArgs(d *pb.HostDirectory) []string {
	owner := func(id uint32) string { return "squash-guest:0:" + strconv.FormatUint(uint64(id), 10) + ":4294967295" }
	return []string{
		"--fd=3",
		"--shared-dir=" + d.GetPath(),
		"--sandbox=namespace",
		"--translate-uid=" + owner(d.GetUid()),
		"--translate-gid=" + owner(d.GetGid()),
	}
}

// startVirtiofsd makes the socket of the directory's virtiofsd, gives it to the
// Machine's user alone, and starts virtiofsd on it as the supervisor's child. It
// returns the process's id. The supervisor reaps it with its other children, and
// the namespace ends when it does (see reap).
func startVirtiofsd(req *pb.StartRequest) (int, error) {
	d := req.GetHostDirectory()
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
	cmd := exec.Command(d.GetVirtiofsd(), virtiofsdArgs(d)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start virtiofsd: %w", err)
	}
	return cmd.Process.Pid, nil
}

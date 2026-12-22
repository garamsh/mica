package node

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// maxLinks bounds the symbolic links one path's resolution follows, as the
// kernel's own limit does.
const maxLinks = 40

// inHostRoot answers where the host's path p is under root, the host's root
// file system as the node agent sees it, following each symbolic link on the
// way inside root: an absolute link, such as the /var/run that links to
// /run, names a path of the host, not of the node agent's own file system.
func inHostRoot(root, p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not an absolute path", p)
	}
	rest := strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/")
	resolved := "/"
	for links := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		target, err := os.Readlink(filepath.Join(root, next))
		var pathErr *os.PathError
		switch {
		case errors.As(err, &pathErr) && errors.Is(pathErr.Err, unix.EINVAL):
			resolved = next // not a link
			continue
		case err != nil:
			return "", err
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("%q: too many levels of symbolic links", p)
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return filepath.Join(root, resolved), nil
}

// listenInNetNS listens on address in the network namespace at path. The
// socket stays in that namespace whatever thread later accepts on it. The
// listen is made on a thread of its own that is never handed back: it ends,
// in whatever namespace it is left, with its goroutine.
func listenInNetNS(path, address string) (net.Listener, error) {
	type listened struct {
		lis net.Listener
		err error
	}
	done := make(chan listened, 1)
	go func() {
		runtime.LockOSThread()
		ns, err := os.Open(path)
		if err != nil {
			done <- listened{err: err}
			return
		}
		defer ns.Close()
		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			done <- listened{err: fmt.Errorf("enter the network namespace %s: %w", path, err)}
			return
		}
		lis, err := net.Listen("tcp", address)
		done <- listened{lis: lis, err: err}
	}()
	r := <-done
	return r.lis, r.err
}

// Package unixsocket listens on a Unix socket whose permissions say who may
// connect.
package unixsocket

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// Listen listens on a Unix socket at path with the permissions mode, which it
// has from the start. It makes the socket's directory when there is none, open
// to others only where the socket is, and first removes the socket an earlier
// run left.
func Listen(path string, mode fs.FileMode) (net.Listener, error) {
	dir := fs.FileMode(0o700)
	if mode&0o077 != 0 {
		dir = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(path), dir); err != nil {
		return nil, fmt.Errorf("socket directory: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove the old socket: %w", err)
	}
	old := syscall.Umask(int(0o777 &^ mode))
	lis, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}

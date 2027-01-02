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
// run left. Anything else at path stays, and is an error.
func Listen(path string, mode fs.FileMode) (net.Listener, error) {
	dir := fs.FileMode(0o700)
	if mode&0o077 != 0 {
		dir = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(path), dir); err != nil {
		return nil, fmt.Errorf("socket directory: %w", err)
	}
	if err := removeLeft(path); err != nil {
		return nil, err
	}
	old := syscall.Umask(int(0o777 &^ mode))
	lis, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}

// removeLeft removes the socket an earlier run left at path, if there is one.
// Anything else there stays, and is an error.
func removeLeft(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err == nil && info.Mode().Type() != fs.ModeSocket:
		return fmt.Errorf("remove the old socket: %s is no socket", path)
	case err == nil:
		err = os.Remove(path)
	}
	if err != nil {
		return fmt.Errorf("remove the old socket: %w", err)
	}
	return nil
}

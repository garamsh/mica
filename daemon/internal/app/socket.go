package app

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// umaskMu serializes the process-wide umask change around creating a socket.
var umaskMu sync.Mutex

// listen creates the Unix socket at the configured path with the configured
// mode and group. The socket is created with no permission for anyone and
// opened up after its group is set, so no client reaches it with a looser
// permission than configured, even for an instant.
func listen(c SocketConfig) (net.Listener, error) {
	mode, err := c.perm()
	if err != nil {
		return nil, err
	}
	gid := -1
	if c.Group != "" {
		g, err := user.LookupGroup(c.Group)
		if err != nil {
			return nil, fmt.Errorf("socket.group: %w", err)
		}
		if gid, err = strconv.Atoi(g.Gid); err != nil {
			return nil, fmt.Errorf("socket.group %q has the group ID %q", c.Group, g.Gid)
		}
	}
	if err := makeSocketDir(filepath.Dir(c.Path), gid); err != nil {
		return nil, err
	}
	// A socket left by a previous run is removed; any other file is not ours.
	if info, err := os.Lstat(c.Path); err == nil {
		if info.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", c.Path)
		}
		if err := os.Remove(c.Path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	umaskMu.Lock()
	old := syscall.Umask(0o777)
	l, err := net.Listen("unix", c.Path)
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", c.Path, err)
	}
	if err := os.Chown(c.Path, -1, gid); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("set the group of %s: %w", c.Path, err)
	}
	if err := os.Chmod(c.Path, mode); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("set the mode of %s: %w", c.Path, err)
	}
	return l, nil
}

// makeSocketDir makes the socket's directory and any missing parent, such as a
// handler's directory under a /run/mica nothing else made: each 0750 and, when
// the socket has a group, of that group, so a client the socket admits can
// reach it. A directory that exists is left as it is.
func makeSocketDir(dir string, gid int) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the socket's directory: %w", err)
		}
		missing = append(missing, d)
		if d == filepath.Dir(d) {
			break
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("make the socket's directory: %w", err)
	}
	for _, d := range missing {
		if err := os.Chown(d, -1, gid); err != nil {
			return fmt.Errorf("set the group of %s: %w", d, err)
		}
	}
	return nil
}

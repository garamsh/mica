package supervision

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// waitReadable waits until the pidfd is readable, which is when its process
// has terminated, or until ctx ends. It looks once whatever ctx says.
func waitReadable(ctx context.Context, pidfd int) error {
	for {
		slice := 10
		if ctx.Err() != nil {
			slice = 0
		}
		fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, slice)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if slice == 0 {
			return fmt.Errorf("still running: %w", ctx.Err())
		}
	}
}

// waitNamespaceEmpty waits until no process is in the PID namespace whose
// /proc/<pid>/ns/pid link reads ns. The kernel kills the namespace's processes
// when its init ends, and that happens after the init's pidfd turns readable. It
// looks once whatever ctx says.
func waitNamespaceEmpty(ctx context.Context, ns string) error {
	for {
		if !namespaceOccupied(ns) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("processes remain: %w", err)
		}
		time.Sleep(time.Millisecond)
	}
}

// namespaceOccupied reports whether a process of the host is in the namespace.
func namespaceOccupied(ns string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		if link, err := os.Readlink("/proc/" + e.Name() + "/ns/pid"); err == nil && link == ns {
			return true
		}
	}
	return false
}

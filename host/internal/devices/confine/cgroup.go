package confine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// prepareCgroup makes the parent of the processes' cgroups and ends what an earlier mica-node left
// there.
func prepareCgroup(parent string) error {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create the cgroup of the device readers: %w", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		left := filepath.Join(parent, e.Name())
		if err := os.WriteFile(filepath.Join(left, "cgroup.kill"), []byte("1"), 0o644); err != nil && !absent(err) {
			return fmt.Errorf("end the device reader left in %s: %w", left, err)
		}
		if err := removeCgroup(left); err != nil {
			return err
		}
	}
	const controllers = "+memory +pids"
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(controllers), 0o644); err != nil {
		return fmt.Errorf("enable %q in %s: %w", controllers, parent, err)
	}
	return nil
}

func makeCgroup(dir string, memoryBytes uint64) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return fmt.Errorf("create the device reader's cgroup: %w", err)
	}
	for _, f := range []struct{ name, value string }{
		{"memory.max", strconv.FormatUint(memoryBytes, 10)},
		{"memory.oom.group", "1"},
		{"pids.max", strconv.Itoa(maxTasks)},
	} {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.value), 0o644); err != nil {
			return errors.Join(fmt.Errorf("limit the device reader: %w", err), removeCgroup(dir))
		}
	}
	// The file is absent on a kernel without swap accounting, which has no swap to limit.
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0o644); err != nil && !absent(err) {
		return errors.Join(fmt.Errorf("limit the device reader's swap: %w", err), removeCgroup(dir))
	}
	return nil
}

// removeCgroup removes a cgroup whose processes ended or were killed. The kernel lets go of one a
// moment after its last process.
func removeCgroup(dir string) error {
	const patience = 5 * time.Second
	for end := time.Now().Add(patience); ; time.Sleep(10 * time.Millisecond) {
		err := os.Remove(dir)
		if err == nil || absent(err) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) || time.Now().After(end) {
			return fmt.Errorf("remove the device reader's cgroup: %w", err)
		}
	}
}

// above says whether the kernel ended a process of the cgroup for its memory.
func above(dir string) bool {
	events, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(events)) {
		if n, ok := strings.CutPrefix(strings.TrimSpace(line), "oom_kill "); ok {
			return n != "0"
		}
	}
	return false
}

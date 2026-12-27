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

// cpuWeight is the share of a busy node's processors that all readers have together, where a group has
// 100 by default. Within it each reader has as much as another, so what one guest has its reader do
// takes the time of no other computer's.
const cpuWeight = 20

// prepareCgroup makes the parent of the processes' cgroups and ends what an earlier mica-node left
// there.
func prepareCgroup(parent string, memoryBytes uint64) error {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create the cgroup of the device readers: %w", err)
	}
	// Those that run in the directory itself are nobody's reader, as in the root of the hierarchy.
	if there, err := os.ReadFile(filepath.Join(parent, "cgroup.procs")); err != nil {
		return fmt.Errorf("%s is no cgroup: %w", parent, err)
	} else if len(there) > 0 {
		return fmt.Errorf("the cgroup %s has processes of its own and is not the device readers'", parent)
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
		if err := set(left, "cgroup.kill", "1"); err != nil && !absent(err) {
			return fmt.Errorf("end the device reader left in %s: %w", left, err)
		}
		if err := removeCgroup(left); err != nil {
			return err
		}
	}
	const controllers = "+cpu +memory +pids"
	if err := set(parent, "cgroup.subtree_control", controllers); err != nil {
		return fmt.Errorf("enable %q in %s: %w", controllers, parent, err)
	}
	if err := set(parent, "cpu.weight", strconv.Itoa(cpuWeight)); err != nil {
		return fmt.Errorf("set the processor time of the device readers: %w", err)
	}
	// Above it the kernel ends the largest of them.
	if err := set(parent, "memory.max", strconv.FormatUint(memoryBytes, 10)); err != nil {
		return fmt.Errorf("limit the memory of the device readers together: %w", err)
	}
	return nil
}

// set writes a file of a cgroup. It makes none, so one the kernel does not have is absent.
func set(cgroup, name, value string) error {
	f, err := os.OpenFile(filepath.Join(cgroup, name), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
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
		if err := set(dir, f.name, f.value); err != nil {
			return errors.Join(fmt.Errorf("limit the device reader: %w", err), removeCgroup(dir))
		}
	}
	// The file is absent on a kernel without swap accounting, which has no swap to limit.
	if err := set(dir, "memory.swap.max", "0"); err != nil && !absent(err) {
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

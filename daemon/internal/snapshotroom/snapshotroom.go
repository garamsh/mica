// Package snapshotroom holds how much of a Machine's memory limit a snapshot
// needs free. A VMM writes a snapshot through the page cache, which counts
// against the limit of its cgroup and of the Pod's: with too little room the
// kernel ends the VMM rather than the write (issue 1420).
package snapshotroom

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// Bytes is the room below a memory limit that a snapshot is written in: the
// supervisor sets the VMM cgroup's memory.high this far below its memory.max,
// where the kernel throttles the writer, and Check refuses a snapshot when any
// limit above the VMM leaves less. It is a chosen margin for the dirty and
// written-back page cache of a write throttled to it, not a measured minimum:
// the least a full guest was measured to leave at a suspend is 116 MiB.
const Bytes = 32 << 20

// vmmCgroup is the VMM's cgroup below the one its Machine's state records
// (package supervision).
const vmmCgroup = "vmm"

// shortError is Check's refusal: a rule forbids the snapshot, so the call's
// outcome is precondition failed (runtime-api.md §Calling rules).
type shortError string

func (e shortError) Error() string        { return string(e) }
func (e shortError) Is(target error) bool { return target == machine.ErrPreconditionFailed }

// Check fails when a memory limit over the VMM of the Machine whose run
// directory is runDir leaves less than the write of a snapshot may take beside
// what the kernel cannot reclaim: Bytes, and for a VMM that reads its guest
// memory as it is first touched, what the write may still have it read. That
// VMM is given as lazyGuest, its guest memory's size, and stored, the bytes of
// the chunks the snapshot it was restored from holds; both are 0 for any
// other. A Machine whose state records no cgroup is not checked.
func Check(runDir string, lazyGuest, stored uint64) error {
	state := statedir.Of(runDir)
	own, err := record(statedir.Cgroup(state))
	if err != nil {
		return err
	}
	vmm, err := record(statedir.VMMCgroup(state))
	if err != nil {
		return err
	}
	// A VMM an earlier release started records no cgroup of its own.
	if vmm == "" && own != "" {
		vmm = filepath.Join(own, vmmCgroup)
	}
	if vmm == "" {
		return nil
	}
	var faultIn int64
	if lazyGuest > 0 {
		// What the write may read is at most the guest memory not resident,
		// the VMM cgroup's anonymous memory being that read already and the
		// VMM's own few MiB, which Bytes covers, and at most what the
		// snapshot stores: a page it stores no chunk of is mapped with the
		// kernel's zero page, which charges nothing.
		figures, err := stat(vmm)
		if err != nil {
			return fmt.Errorf("read the memory of %s: %w", vmm, err)
		}
		faultIn = max(min(int64(lazyGuest)-figures["anon"], int64(stored)), 0)
	}
	for dir := vmm; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		limit, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if errors.Is(err, fs.ErrNotExist) {
			// The root of the hierarchy, or above it, has no limit.
			break
		}
		if err != nil {
			return fmt.Errorf("read the memory limit of %s: %w", dir, err)
		}
		if strings.TrimSpace(string(limit)) == "max" {
			continue
		}
		room, err := roomIn(dir, strings.TrimSpace(string(limit)))
		if err != nil {
			return fmt.Errorf("read the memory of %s: %w", dir, err)
		}
		if room >= Bytes+faultIn {
			continue
		}
		msg := fmt.Sprintf("not enough memory to write a snapshot: the limit of %s MiB on cgroup %s leaves %d MiB, and the write takes %d", mib(strings.TrimSpace(string(limit))), dir, max(room, 0)>>20, (Bytes+faultIn)>>20)
		if faultIn > 0 {
			msg += fmt.Sprintf(", %d of it guest memory the write may still read from the snapshot the VM was restored from", faultIn>>20)
		}
		// The Pod's own limit is the one on the parent of the Machine's
		// cgroup; no other is raised by giving the Pod more.
		if own != "" && dir == filepath.Dir(own) && strings.Contains(filepath.Base(dir), "pod") {
			msg += ": give the Pod more memory"
		}
		return shortError(msg)
	}
	return nil
}

// record is the cgroup path a state file holds, "" when there is none.
func record(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the Machine's cgroup: %w", err)
	}
	return string(raw), nil
}

// stat is the figures of the memory.stat of the cgroup dir.
func stat(dir string) (map[string]int64, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return nil, err
	}
	figures := map[string]int64{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		name, value, _ := strings.Cut(line, " ")
		figures[name], _ = strconv.ParseInt(value, 10, 64)
	}
	return figures, nil
}

// roomIn is the limit less what the cgroup holds that the kernel cannot
// reclaim: all it holds but the page cache of files, which is written back and
// dropped, and the reclaimable slab.
func roomIn(dir, limit string) (int64, error) {
	max, err := strconv.ParseInt(limit, 10, 64)
	if err != nil {
		return 0, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, err
	}
	current, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, err
	}
	figures, err := stat(dir)
	if err != nil {
		return 0, err
	}
	reclaimable := figures["slab_reclaimable"]
	if cache := figures["file"] - figures["shmem"]; cache > 0 {
		reclaimable += cache
	}
	return max - (current - reclaimable), nil
}

func mib(limit string) string {
	n, _ := strconv.ParseInt(limit, 10, 64)
	return strconv.FormatInt(n>>20, 10)
}

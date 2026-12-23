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

	"github.com/garamsh/mica/daemon/internal/statedir"
)

// Bytes is the room below a memory limit that a snapshot is written in: the
// supervisor sets the VMM cgroup's memory.high this far below its memory.max,
// where the kernel throttles the writer, and Check refuses a snapshot when any
// limit above the VMM leaves less.
const Bytes = 32 << 20

// vmmCgroup is the VMM's cgroup below the one its Machine's state records
// (package supervision).
const vmmCgroup = "vmm"

// Check fails when a memory limit over the VMM of the Machine whose run
// directory is runDir leaves less than Bytes beside what the kernel cannot
// reclaim. A Machine whose state records no cgroup is not checked.
func Check(runDir string) error {
	own, err := os.ReadFile(statedir.Cgroup(statedir.Of(runDir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the Machine's cgroup: %w", err)
	}
	for dir := filepath.Join(string(own), vmmCgroup); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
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
		if room < Bytes {
			return fmt.Errorf("the memory limit of %s MiB leaves %d MiB to write a snapshot in, and it takes %d: give the Pod more memory", mib(strings.TrimSpace(string(limit))), max(room, 0)>>20, Bytes>>20)
		}
	}
	return nil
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
	stat, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return 0, err
	}
	figures := map[string]int64{}
	for line := range strings.SplitSeq(string(stat), "\n") {
		name, value, _ := strings.Cut(line, " ")
		figures[name], _ = strconv.ParseInt(value, 10, 64)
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

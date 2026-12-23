package supervision

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

const (
	// reportedTail is how much of the end of each file a report of an ended
	// VMM holds, and reportedLogs how many of the run directory's logs.
	reportedTail = 2048
	reportedLogs = 4
	// exitedCleanly is in the supervisor's log of a VMM that ended with exit
	// status 0 (supervisor, "the VMM ended"), as a guest's own shutdown ends it.
	exitedCleanly = `the VMM ended pid=`
	cleanStatus   = `status="exit status 0"`
)

// reportEnded logs why the supervisor of a Machine that nothing here ended has
// ended: its own log, which names how the VMM ended, what the kernel counted
// against the VMM's cgroup, and the end of each log in the run directory. It
// is read here because the cgroup goes next and the state directory with the
// Machine. A VMM that exited with status 0 is reported by one line alone.
func (a *Adapter) reportEnded(id machine.MachineID) {
	dir, err := a.machineDir(id)
	if err != nil {
		return
	}
	supervisor := fileTail(statedir.SupervisorLog(dir), reportedTail)
	for line := range strings.SplitSeq(supervisor, "\n") {
		if strings.Contains(line, exitedCleanly) && strings.HasSuffix(line, cleanStatus) {
			slog.Info("a Machine's VMM exited", "machine", id, "supervisor_log", line)
			return
		}
	}
	attrs := []any{"machine", id, "supervisor_log", supervisor}

	cgroup := filepath.Join(a.cfg.VMMCgroup, string(id))
	if own, err := os.ReadFile(statedir.Cgroup(dir)); err == nil {
		cgroup = filepath.Join(string(own), machineVMMCgroup)
	}
	attrs = append(attrs, "memory_events", fileTail(filepath.Join(cgroup, "memory.events"), reportedTail))

	// The run directory is the VMM user's, so what it names is bounded in
	// number and in size, and a link is not followed.
	run := statedir.Run(dir)
	entries, _ := os.ReadDir(run)
	n := 0
	for _, e := range entries {
		if n < reportedLogs && e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".log") {
			attrs = append(attrs, e.Name(), fileTail(filepath.Join(run, e.Name()), reportedTail))
			n++
		}
	}
	slog.Warn("a Machine's VMM ended", attrs...)
}

// fileTail is at most the last n bytes of the regular file at path, or why it
// could not be read.
func fileTail(path string, n int64) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err.Error()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err.Error()
	}
	// A cgroup's files are regular and have no size.
	if !info.Mode().IsRegular() {
		return path + " is not a regular file"
	}
	if info.Size() > n {
		if _, err := f.Seek(info.Size()-n, io.SeekStart); err != nil {
			return err.Error()
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return err.Error()
	}
	return tail(raw, int(n))
}

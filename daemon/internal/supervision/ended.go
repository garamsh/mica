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
	// VMM holds, and consoleSearched how much of the console's end is searched
	// for guestPanic.
	reportedTail    = 2048
	consoleSearched = 64 << 10
	guestPanic      = "Kernel panic"
	// exitedCleanly is in the supervisor's log of a VMM that ended with exit
	// status 0 (supervisor, "the VMM ended"), as a guest's own shutdown ends it.
	exitedCleanly = `the VMM ended pid=`
	cleanStatus   = `status="exit status 0"`
)

// ownLogs are the logs in the run directory that the VMMs and the page server
// write of themselves. The console's log is not among them: a guest can print
// secrets, which the node's log must not hold.
var ownLogs = []string{"firecracker.log", "cloud-hypervisor.log", "pageserver.log"}

// endReport reads why the supervisor of a Machine that nothing here ended has
// ended: its own log, which names how the VMM ended, what the kernel counted
// against the VMM's cgroup, the end of each of ownLogs, and whether the console
// ends in a kernel panic. It reads here because the cgroup goes next and the
// state directory with the Machine, and returns the function that logs it, for
// the caller to run without a.mu. A VMM that exited with status 0 is reported
// by one line alone.
func (a *Adapter) endReport(id machine.MachineID) (log func()) {
	dir, err := a.machineDir(id)
	if err != nil {
		return func() {}
	}
	// The run directory is the VMM user's, so what is read in it is bounded in
	// size, and a link is not followed.
	run := statedir.Run(dir)
	var guest []any
	if strings.Contains(fileTail(statedir.VMMLog(run), consoleSearched), guestPanic) {
		guest = []any{"console", "its end holds a kernel panic of the guest"}
	}

	supervisor := fileTail(statedir.SupervisorLog(dir), reportedTail)
	for line := range strings.SplitSeq(supervisor, "\n") {
		if strings.Contains(line, exitedCleanly) && strings.HasSuffix(line, cleanStatus) {
			attrs := append([]any{"machine", id, "supervisor_log", line}, guest...)
			return func() { slog.Info("a Machine's VMM exited", attrs...) }
		}
	}
	attrs := append([]any{"machine", id, "supervisor_log", supervisor}, guest...)

	cgroup := filepath.Join(a.cfg.VMMCgroup, string(id))
	if own, err := os.ReadFile(statedir.Cgroup(dir)); err == nil {
		cgroup = filepath.Join(string(own), machineVMMCgroup)
	}
	attrs = append(attrs, "memory_events", fileTail(filepath.Join(cgroup, "memory.events"), reportedTail))

	if events := fileTail(filepath.Join(a.pageServerCgroups(), string(id), "memory.events"), reportedTail); strings.Contains(events, "oom_kill") {
		attrs = append(attrs, "page_server_memory_events", events)
	}

	for _, name := range ownLogs {
		path := filepath.Join(run, name)
		if _, err := os.Lstat(path); err == nil {
			attrs = append(attrs, name, fileTail(path, reportedTail))
		}
	}
	return func() { slog.Warn("a Machine's VMM ended", attrs...) }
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

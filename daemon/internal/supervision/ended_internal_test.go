package supervision

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// A supervisor whose VMM was gone after its start is reported with the end of
// its own log, which holds what its virtiofsd wrote, and the end of the VMM's.
func TestEndedTail_GivesTheEndOfTheSupervisorsAndTheVMMsLogs(t *testing.T) {
	dir := t.TempDir()
	run := statedir.Run(dir)
	require.NoError(t, os.Mkdir(run, 0o700))
	early := "an early line of the supervisor"
	require.NoError(t, os.WriteFile(statedir.SupervisorLog(dir),
		[]byte(early+"\n"+strings.Repeat("a line of the supervisor\n", 200)+"virtiofsd: Error entering sandbox\nvirtiofsd ended; ending the namespace\n"), 0o600))
	require.NoError(t, os.WriteFile(statedir.VMMLog(run), []byte("Error booting VM: the virtio-fs device\n"), 0o600))

	got := endedTail(context.Background(), dir, run)
	assert.Contains(t, got, "virtiofsd: Error entering sandbox\nvirtiofsd ended; ending the namespace\nthe VMM's log ends with:\nError booting VM: the virtio-fs device")
	assert.NotContains(t, got, early, "only the end of the supervisor's log")
}

// The VMM's log is in the run directory, which the VMM's user owns: a link put
// there in its place is not followed, and the control, the file itself, is read.
func TestEndedTail_DoesNotFollowALinkInPlaceOfTheVMMsLog(t *testing.T) {
	dir := t.TempDir()
	run := statedir.Run(dir)
	require.NoError(t, os.Mkdir(run, 0o700))
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte("a host file the VMM's user cannot read"), 0o600))
	require.NoError(t, os.Symlink(secret, statedir.VMMLog(run)))

	assert.NotContains(t, endedTail(context.Background(), dir, run), "a host file")

	require.NoError(t, os.Remove(statedir.VMMLog(run)))
	require.NoError(t, os.WriteFile(statedir.VMMLog(run), []byte("a host file's name in the VMM's own log"), 0o600))
	assert.Contains(t, endedTail(context.Background(), dir, run), "a host file's name in the VMM's own log", "the control: the log itself is read")
}

// endedNode is an Adapter with one Machine whose supervisor has ended, leaving
// its socket, and the log it will be read from. It answers what slog writes.
func endedNode(t *testing.T, supervisorLog string) (*Adapter, *bytes.Buffer) {
	t.Helper()
	a := &Adapter{
		cfg:      Config{Dir: t.TempDir(), VMMCgroup: t.TempDir()},
		starting: map[machine.MachineID]int{},
		ending:   map[machine.MachineID]int{},
	}
	dir := filepath.Join(a.cfg.Dir, "m")
	run := statedir.Run(dir)
	require.NoError(t, os.MkdirAll(run, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(a.cfg.VMMCgroup, "m"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(a.cfg.VMMCgroup, "m", "memory.events"), []byte("oom_kill 1\n"), 0o600))
	require.NoError(t, os.WriteFile(statedir.SupervisorSocket(dir), nil, 0o600))
	require.NoError(t, os.WriteFile(statedir.SupervisorLog(dir), []byte(supervisorLog), 0o600))
	require.NoError(t, os.WriteFile(statedir.VMMLog(run), []byte("the console's last line\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(run, "firecracker.log"), []byte("the VMM's own last line\n"), 0o600))

	logged := &bytes.Buffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return a, logged
}

func TestRemoveEnded_LogsOnceWhyTheVMMEnded(t *testing.T) {
	a, logged := endedNode(t, `2026/12/23 08:01:15 INFO the VMM ended pid=2 status="signal: killed"`+"\n")
	sock := statedir.SupervisorSocket(filepath.Join(a.cfg.Dir, "m"))

	_ = a.removeEnded("m", sock)

	for _, want := range []string{"level=WARN", "signal: killed", "oom_kill 1", "the VMM's own last line"} {
		assert.Contains(t, logged.String(), want)
	}
	assert.NotContains(t, logged.String(), "the console's last line", "a guest's console can hold secrets")
	assert.NotContains(t, logged.String(), "kernel panic")
	logged.Reset()
	_ = a.removeEnded("m", sock)
	assert.Empty(t, logged.String(), "a later look reports nothing")
}

func TestRemoveEnded_ReportsACleanExitWithoutItsLogs(t *testing.T) {
	a, logged := endedNode(t, `2026/12/23 08:01:15 INFO the VMM ended pid=2 status="exit status 0"`+"\n")

	_ = a.removeEnded("m", statedir.SupervisorSocket(filepath.Join(a.cfg.Dir, "m")))

	assert.Contains(t, logged.String(), "level=INFO")
	assert.NotContains(t, logged.String(), "the VMM's own last line")
}

func TestRemoveEnded_ReportsNothingOfASupervisorATerminateIsEnding(t *testing.T) {
	a, logged := endedNode(t, "")
	sock := statedir.SupervisorSocket(filepath.Join(a.cfg.Dir, "m"))
	end := a.beginEnd("m")

	_ = a.removeEnded("m", sock)

	assert.Empty(t, logged.String())
	end()
	require.NoError(t, os.WriteFile(sock, nil, 0o600))
	_ = a.removeEnded("m", sock)
	assert.Contains(t, logged.String(), "level=WARN", "the control: with no Terminate the same end is reported")
}

// A guest that panics and reboots ends Firecracker with exit status 0: the
// panic is named, and the console that holds it is not logged.
func TestRemoveEnded_NamesAGuestsPanicWithoutItsConsole(t *testing.T) {
	a, logged := endedNode(t, `2026/12/23 08:01:15 INFO the VMM ended pid=2 status="exit status 0"`+"\n")
	dir := filepath.Join(a.cfg.Dir, "m")
	require.NoError(t, os.WriteFile(statedir.VMMLog(statedir.Run(dir)),
		[]byte("a password the guest printed\nKernel panic - not syncing: sysrq triggered crash\n"), 0o600))

	_ = a.removeEnded("m", statedir.SupervisorSocket(dir))

	assert.Contains(t, logged.String(), "kernel panic of the guest")
	assert.NotContains(t, logged.String(), "password")
	assert.NotContains(t, logged.String(), "sysrq")
}

func TestRemoveEnded_ReportsOnlyTheEndOfALogAndFollowsNoLink(t *testing.T) {
	a, logged := endedNode(t, "")
	dir := filepath.Join(a.cfg.Dir, "m")
	run := statedir.Run(dir)
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte("a host file"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(run, "firecracker.log")))
	require.NoError(t, os.Symlink(secret, filepath.Join(run, "firecracker.log")))
	require.NoError(t, os.WriteFile(filepath.Join(run, "pageserver.log"),
		[]byte("an early line\n"+strings.Repeat("a line\n", reportedTail)+"the last line\n"), 0o600))

	_ = a.removeEnded("m", statedir.SupervisorSocket(dir))

	assert.Contains(t, logged.String(), "the last line")
	assert.NotContains(t, logged.String(), "an early line")
	assert.NotContains(t, logged.String(), "a host file")
}

func TestTerminate_ReportsASupervisorThatEndedByItself(t *testing.T) {
	a, logged := endedNode(t, "")

	require.NoError(t, a.Terminate(context.Background(), "m"))

	assert.Contains(t, logged.String(), "level=WARN")
}

// A second Terminate finds no supervisor while the first is ending it.
func TestTerminate_ReportsNothingWhileAnotherIsEndingTheSupervisor(t *testing.T) {
	a, logged := endedNode(t, "")
	defer a.beginEnd("m")()

	require.NoError(t, a.Terminate(context.Background(), "m"))

	assert.Empty(t, logged.String())
}

// A supervisor killed before is absent while its VMM still ends: that is no end,
// and the VMM leaves its limits as one with a supervisor does.
func TestTerminate_WaitsForTheProcessesOfAnAbsentSupervisor(t *testing.T) {
	a, _ := endedNode(t, "")
	procs := filepath.Join(a.cfg.VMMCgroup, "m", "cgroup.procs")
	require.NoError(t, os.WriteFile(procs, []byte("4242\n"), 0o600))
	ended := make(chan error, 1)
	go func() { ended <- a.Terminate(context.Background(), "m") }()

	select {
	case err := <-ended:
		t.Fatalf("it returned %v while a process was in the Machine's cgroup", err)
	case <-time.After(1500 * time.Millisecond):
	}
	killed, err := os.ReadFile(filepath.Join(a.cfg.VMMCgroup, "m", "cgroup.kill"))
	require.NoError(t, err)
	assert.Equal(t, "1", string(killed))
	unlimited := filepath.Join(a.endingCgroups(), "m", "cgroup.procs")
	moved, err := os.ReadFile(unlimited)
	require.NoError(t, err)
	assert.Equal(t, "4242", string(moved))
	// In a directory that is no cgroup the process is in both files.
	require.NoError(t, os.WriteFile(procs, nil, 0o600))
	require.NoError(t, os.WriteFile(unlimited, nil, 0o600))
	assert.NoError(t, <-ended)
}

func TestWaitCgroupsEmpty_NamesWhatRemains(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte("4242\n"), 0o600))
	assert.ErrorContains(t, waitCgroupsEmpty(t.Context(), []string{filepath.Join(dir, "absent"), dir}, 0), "4242")
}

// A caller that has no more time still learns whether the processes are gone.
func TestWaitCgroupsEmpty_LooksOnceWithAContextThatHasEnded(t *testing.T) {
	dir := t.TempDir()
	procs := filepath.Join(dir, "cgroup.procs")
	require.NoError(t, os.WriteFile(procs, []byte("4242\n"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, waitCgroupsEmpty(ctx, []string{dir}, time.Hour), context.Canceled)
	require.NoError(t, os.WriteFile(procs, nil, 0o600))
	assert.NoError(t, waitCgroupsEmpty(ctx, []string{dir}, time.Hour))
}

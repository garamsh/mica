package supervision_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/daemon/internal/fencing"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/supervision"
	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

var ctx = context.Background()

// requireTree requires a process tree in the namespace that holds the VMM and
// a process daemonized out of the VMM's own tree, both of the Machine's user,
// beside the supervisor, which is root's.
func requireTree(t *testing.T, ns string) {
	t.Helper()
	got := members(ns)
	require.GreaterOrEqual(t, len(got), 3, "the supervisor, the VMM and the daemonized process are in the namespace: %v", got)
	users := 0
	for _, uid := range got {
		if uid == int(vmmUser.UID) {
			users++
		}
	}
	require.GreaterOrEqual(t, users, 2, "the VMM and the daemonized process run as the Machine's user: %v", got)
}

func TestExpiry_EndsTheProcessTree(t *testing.T) {
	n := newNode(t)
	expiry, ns := n.run(t, "m", 2*time.Second)
	requireTree(t, ns)

	// Control: the tree is alive until the expiry.
	time.Sleep(time.Second)
	assert.NotEmpty(t, members(ns), "the tree lives before the expiry")

	d := untilEnds(t, "expiry reached, from the expiry", ns, expiry)
	assert.GreaterOrEqual(t, d, time.Duration(0)-time.Millisecond, "nothing ended before the expiry")
	assert.Less(t, d, time.Second)
}

// The supervisor's locked memory counts against the Pod's limit: what it maps
// of files is locked whole, so its path to exit takes no page-in, and what it
// never touches is not populated. Rss is what is read: the kernel divides
// Locked by the processes that share a page.
func TestSupervisor_LocksItsFilesWholeAndNoUntouchedMemory(t *testing.T) {
	n := newNode(t)
	n.run(t, "m", time.Hour)
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(supervisorOf(t, "m")) + "/smaps")
	require.NoError(t, err)

	var file, locked, size, rss int
	var fileMapping bool
	for line := range strings.SplitSeq(string(raw), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case !strings.HasSuffix(f[0], ":"):
			fileMapping = len(f) >= 6 && strings.HasPrefix(f[1], "r") && strings.HasPrefix(f[5], "/")
		case f[0] == "Size:":
			size, err = strconv.Atoi(f[1])
			require.NoError(t, err)
		case f[0] == "Rss:":
			rss, err = strconv.Atoi(f[1])
			require.NoError(t, err)
		case f[0] == "VmFlags:" && slices.Contains(f, "lo"):
			locked += rss
			if fileMapping {
				file++
				assert.Equal(t, size, rss, "a mapping of a file is locked whole")
			}
		}
	}
	require.NotZero(t, file, "the setup: the program's locked mappings were read")
	t.Logf("locked: %d KiB", locked)
	assert.Less(t, locked, 40<<10, "KiB locked")
}

func TestSupervisorKilled_EndsTheProcessTreeAtOnce(t *testing.T) {
	n := newNode(t)
	_, ns := n.run(t, "m", time.Hour)
	requireTree(t, ns)
	sup := supervisorOf(t, "m")

	// Control: killing the daemonized process, which is not the supervisor and
	// not the VMM, leaves the supervisor and the rest of the tree running.
	sleepers := inCgroup("m", " sleeper ")
	require.Len(t, sleepers, 1)
	require.NoError(t, syscall.Kill(sleepers[0], syscall.SIGKILL))
	time.Sleep(100 * time.Millisecond)
	assert.NotEmpty(t, processes("--machine m "), "the supervisor outlives a process of its tree")

	killed := boottime(t)
	require.NoError(t, syscall.Kill(sup, syscall.SIGKILL))
	d := untilEnds(t, "supervisor SIGKILLed, from the kill", ns, killed)
	assert.Less(t, d, 500*time.Millisecond, "the tree ends at once")
}

func TestMicadGone_TheSupervisorStillEndsTheTreeAtExpiry(t *testing.T) {
	dir := shortDir(t)
	expiry := boottime(t) + int64(2500*time.Millisecond)
	cmd := exec.Command(os.Args[0], "__micad__", dir, "m", strconv.FormatInt(expiry, 10))
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	buf := make([]byte, 16)
	k, _ := out.Read(buf)
	require.Equal(t, "started", strings.TrimSpace(string(buf[:k])))
	untilReady(t, runDir(dir, "m"))
	ns := namespaceOf(supervisorOf(t, "m"))
	requireTree(t, ns)

	// Control: with micad alive the supervisor is its child.
	assert.Equal(t, cmd.Process.Pid, parentOf(t, supervisorOf(t, "m")))

	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	time.Sleep(200 * time.Millisecond)
	assert.NotEmpty(t, members(ns), "the tree outlives micad's side")

	d := untilEnds(t, "micad's side gone", ns, expiry)
	assert.Less(t, d, time.Second)
}

func parentOf(t *testing.T, pid int) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	require.NoError(t, err)
	s := string(raw)
	f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
	ppid, err := strconv.Atoi(f[1])
	require.NoError(t, err)
	return ppid
}

func TestRenewal_ExtendsAndShortens(t *testing.T) {
	t.Run("without a renewal the original expiry holds", func(t *testing.T) {
		n := newNode(t)
		expiry, ns := n.run(t, "m", 1500*time.Millisecond)
		d := untilEnds(t, "no renewal", ns, expiry)
		assert.Less(t, d, time.Second)
	})
	t.Run("extended", func(t *testing.T) {
		n := newNode(t)
		original, ns := n.run(t, "m", 1500*time.Millisecond)
		extended := original + int64(2*time.Second)
		require.NoError(t, n.a.SetExpiry(ctx, "m", fencing.BootTime(extended)))

		time.Sleep(time.Until(time.Now().Add(time.Duration(original-boottime(t)))) + 500*time.Millisecond)
		assert.NotEmpty(t, members(ns), "the tree outlives the original expiry")
		d := untilEnds(t, "extended", ns, extended)
		assert.Less(t, d, time.Second)
	})
	t.Run("shortened", func(t *testing.T) {
		n := newNode(t)
		_, ns := n.run(t, "m", time.Hour)
		shortened := boottime(t) + int64(time.Second)
		require.NoError(t, n.a.SetExpiry(ctx, "m", fencing.BootTime(shortened)))
		d := untilEnds(t, "shortened", ns, shortened)
		assert.Less(t, d, time.Second)
	})
}

func TestReattach_ANewAdapterFindsTheLiveSupervisors(t *testing.T) {
	first := newNode(t)
	exA, _ := first.run(t, "a", time.Hour)
	exB, nsB := first.run(t, "b", 2*time.Hour)

	// Control: an adapter over another directory finds none.
	other := newNode(t)
	live, err := other.a.Live(ctx)
	require.NoError(t, err)
	assert.Empty(t, live)

	again, err := supervision.New(adapterConfig(first.dir))
	require.NoError(t, err)
	live, err = again.Live(ctx)
	require.NoError(t, err)
	held := map[machine.MachineID]fencing.BootTime{}
	for _, s := range live {
		held[s.Machine] = s.Expiry
	}
	assert.Equal(t, map[machine.MachineID]fencing.BootTime{"a": fencing.BootTime(exA), "b": fencing.BootTime(exB)}, held, "each supervisor and what it holds")

	// The new instance acts on what it found.
	require.NoError(t, again.SetExpiry(ctx, "b", fencing.BootTime(exB+1)))
	live, err = again.Live(ctx)
	require.NoError(t, err)
	for _, s := range live {
		if s.Machine == "b" {
			assert.Equal(t, fencing.BootTime(exB+1), s.Expiry)
		}
	}
	require.NoError(t, again.Terminate(ctx, "b"))
	assert.Empty(t, members(nsB), "Terminate returns once the namespace is empty")
	live, err = again.Live(ctx)
	require.NoError(t, err)
	require.Len(t, live, 1)
	assert.Equal(t, machine.MachineID("a"), live[0].Machine)

	require.NoError(t, again.Terminate(ctx, "b"), "terminating what does not exist succeeds")
}

// olderSupervisor answers as a release that reported less: no process state
// and no API version.
type olderSupervisor struct {
	pb.UnimplementedSupervisorServiceServer
	machine string
	expiry  int64
}

func (o *olderSupervisor) Inspect(context.Context, *pb.InspectRequest) (*pb.InspectResponse, error) {
	return &pb.InspectResponse{MachineId: o.machine, ExpiryBoottimeNs: o.expiry}, nil
}

func (o *olderSupervisor) SetExpiry(_ context.Context, r *pb.SetExpiryRequest) (*pb.SetExpiryResponse, error) {
	o.expiry = r.GetExpiryBoottimeNs()
	return &pb.SetExpiryResponse{ExpiryBoottimeNs: o.expiry}, nil
}

func TestOlderSupervisorAPI_IsStillReached(t *testing.T) {
	n := newNode(t)
	exNew, _ := n.run(t, "new", time.Hour)

	old := &olderSupervisor{machine: "old", expiry: 12345}
	require.NoError(t, os.MkdirAll(filepath.Join(n.dir, "old"), 0o700))
	l, err := net.Listen("unix", filepath.Join(n.dir, "old", "supervisor.sock"))
	require.NoError(t, err)
	g := grpc.NewServer()
	pb.RegisterSupervisorServiceServer(g, old)
	go g.Serve(l)
	t.Cleanup(g.Stop)

	live, err := n.a.Live(ctx)
	require.NoError(t, err)
	held := map[machine.MachineID]fencing.BootTime{}
	for _, s := range live {
		held[s.Machine] = s.Expiry
	}
	// Control: the current supervisor is listed beside it.
	assert.Equal(t, map[machine.MachineID]fencing.BootTime{"new": fencing.BootTime(exNew), "old": 12345}, held)

	require.NoError(t, n.a.SetExpiry(ctx, "old", 777))
	assert.Equal(t, int64(777), old.expiry)
}

func TestStart_RefusesAPassedExpiryAndNoExpiry(t *testing.T) {
	n := newNode(t)
	work := runDir(n.dir, "m")

	err := n.a.Start(ctx, "m", vmmProcess(work), vmmUser, fencing.BootTime(boottime(t)-int64(time.Second)))
	require.Error(t, err, "a passed expiry")
	assert.Contains(t, err.Error(), "passed")
	_, statErr := os.Stat(filepath.Join(work, "vmm.pid"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "no VMM process was started")
	assert.Empty(t, processes("--machine m "))

	// Without an expiry the supervisor itself refuses, run directly in a new
	// PID namespace as the adapter runs it.
	run := func(args ...string) (string, error) {
		cmd := exec.Command(supervisorBin, append([]string{"--socket", filepath.Join(n.dir, "raw.sock"), "--machine", "raw"}, args...)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run()
	require.Error(t, err)
	assert.Contains(t, out, "no expiry")

	// Control: the same command with a future expiry runs until killed.
	cmd := exec.Command(supervisorBin, "--socket", filepath.Join(n.dir, "ok.sock"), "--machine", "ok",
		"--expiry-boottime-ns="+strconv.FormatInt(boottime(t)+int64(time.Hour), 10))
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID}
	require.NoError(t, cmd.Start())
	time.Sleep(300 * time.Millisecond)
	assert.Nil(t, cmd.ProcessState, "the supervisor with an expiry runs")
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// The supervisor never takes root as the Machine's user; the control is the
// nonzero user every other test starts with.
func TestStart_RefusesRootAsTheMachinesUser(t *testing.T) {
	n := newNode(t)
	for name, user := range map[string][2]uint32{"uid 0": {0, 65534}, "gid 0": {65534, 0}, "both 0": {0, 0}} {
		work := runDir(n.dir, "m")
		err := n.a.Start(ctx, "m", vmmProcess(work), machine.User{UID: user[0], GID: user[1]}, fencing.BootTime(boottime(t)+int64(time.Hour)))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "root", name)
		_, statErr := os.Stat(filepath.Join(work, "vmm.pid"))
		assert.ErrorIs(t, statErr, os.ErrNotExist, "%s: no VMM process was started", name)
		assert.Empty(t, processes("--machine m "), "%s: the supervisor that refused is gone", name)
	}
	_, _ = n.run(t, "m", time.Hour)
}

// micad holds a pidfd to the VMM as well as to the supervisor: a new adapter
// that attaches finds both, and its Terminate returns only once the VMM has
// gone too.
func TestVMMPidfd_TerminateWaitsForTheVMM(t *testing.T) {
	n := newNode(t)
	_, ns := n.run(t, "m", time.Hour)
	require.Len(t, inCgroup("m", " vmm "), 1, "control: the VMM runs before Terminate")
	require.NotEmpty(t, members(ns), "control: the namespace is occupied before Terminate")

	again, err := supervision.New(adapterConfig(n.dir))
	require.NoError(t, err)
	require.NoError(t, again.Terminate(ctx, "m"))
	assert.Empty(t, inCgroup("m", " vmm "), "the VMM has ended when Terminate returns")
	assert.Empty(t, members(ns))
}

// A listing that runs while a Terminate ends a supervisor finds its socket
// absent, and must not report the VM the Terminate killed as one that ended.
func TestTerminate_AListingMeanwhileReportsNoEndedVMM(t *testing.T) {
	n := newNode(t)
	n.run(t, "m", time.Hour)
	logged := &bytes.Buffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	listing, stop, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for first := true; ; first = false {
			_, _ = n.a.Live(ctx)
			if first {
				close(listing)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	<-listing

	err := n.a.Terminate(ctx, "m")
	close(stop)
	<-stopped

	require.NoError(t, err)
	assert.NotContains(t, logged.String(), "a Machine's VMM")
}

func TestTerminate_ReturnsOnceTheNamespaceIsEmpty(t *testing.T) {
	n := newNode(t)
	_, ns := n.run(t, "m", time.Hour)
	requireTree(t, ns)
	require.NoError(t, n.a.Terminate(ctx, "m"))
	assert.Empty(t, members(ns))
	live, err := n.a.Live(ctx)
	require.NoError(t, err)
	assert.Empty(t, live)
}

// The adapter names a Machine's run directory under its state directory, and
// only for an identifier that is a directory name.
func TestRunDir_IsUnderTheMachinesStateDirectory(t *testing.T) {
	n := newNode(t)
	got, err := n.a.RunDir("m")
	require.NoError(t, err)
	assert.Equal(t, runDir(n.dir, "m"), got)

	for _, id := range []machine.MachineID{"", ".", "..", "a/b", "../x"} {
		_, err := n.a.RunDir(id)
		assert.Error(t, err, "%q", id)
	}
}

// A description naming another run directory than the adapter's is refused
// before anything is created or handed to the VMM's user; the control, naming
// the adapter's, starts.
func TestStart_RefusesARunDirectoryThatIsNotTheMachines(t *testing.T) {
	n := newNode(t)
	elsewhere := filepath.Join(shortDir(t), "elsewhere")
	proc := vmmProcess(elsewhere)

	err := n.a.Start(ctx, "m", proc, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour)))
	require.Error(t, err)
	assert.NoFileExists(t, elsewhere, "nothing is created at the path the description named")
	assert.NoDirExists(t, filepath.Join(n.dir, "m"), "nor under the Machine's state directory")

	// Control: the same description with the adapter's directory starts.
	_, _ = n.run(t, "m", time.Hour)
	assert.DirExists(t, runDir(n.dir, "m"))
}

func TestStart_RefusesAnIdentifierThatIsNotADirectoryName(t *testing.T) {
	n := newNode(t)
	for _, id := range []machine.MachineID{"", ".", "..", "a/b", "../x"} {
		err := n.a.Start(ctx, id, machine.ProcessDescription{Executable: "/bin/true"}, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour)))
		assert.Error(t, err, "%q", id)
	}
	// Control: an ordinary identifier is accepted.
	_, _ = n.run(t, "ordinary", time.Hour)
}

// A supervisor starts in the configured cgroup, outside the one micad is in; the
// control is a supervisor started with no cgroup, which shares micad's.
func TestCgroup_TheSupervisorStartsOutsideMicadsCgroup(t *testing.T) {
	own, err := os.ReadFile("/proc/self/cgroup")
	require.NoError(t, err)
	dir := filepath.Join("/sys/fs/cgroup", "mica-test-"+strconv.Itoa(os.Getpid()))
	require.NoError(t, os.Mkdir(dir, 0o755), "the test creates a cgroup, which needs a writable cgroup v2 mount")
	t.Cleanup(func() { _ = os.Remove(dir) })

	cgroupOf := func(pid int) string {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
		require.NoError(t, err)
		return strings.TrimSpace(string(raw))
	}
	plain := newNode(t)
	plain.run(t, "plain", time.Hour)
	assert.Equal(t, strings.TrimSpace(string(own)), cgroupOf(supervisorOf(t, "plain")), "control: without a cgroup the supervisor is in micad's")

	cfg := adapterConfig(shortDir(t))
	cfg.Cgroup = dir
	a, err := supervision.New(cfg)
	require.NoError(t, err)
	require.NoError(t, a.Start(ctx, "placed", vmmProcess(runDir(cfg.Dir, "placed")), vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour))))
	t.Cleanup(func() { _ = a.Terminate(ctx, "placed") })
	got := cgroupOf(supervisorOf(t, "placed"))
	assert.Contains(t, got, "mica-test-")
	assert.NotEqual(t, strings.TrimSpace(string(own)), got)
}

// A Start that fails after the VMM cgroup is made removes it, whichever step
// fails; the control is a supervisor binary that cannot be executed, a path
// whose release was already stated at its return.
func TestStart_AFailedStartRemovesTheVMMCgroup(t *testing.T) {
	for name, c := range map[string]struct {
		id     string
		change func(*supervision.Config)
		reason string
	}{
		"the supervisor cgroup cannot be opened": {"nocgroup", func(cfg *supervision.Config) {
			cfg.Cgroup = filepath.Join(shortDir(t), "absent")
		}, "open the supervisor cgroup"},
		"control: the supervisor cannot be executed": {"nobinary", func(cfg *supervision.Config) {
			cfg.Binary = filepath.Join(shortDir(t), "absent")
		}, "start the supervisor"},
	} {
		cfg := adapterConfig(shortDir(t))
		c.change(&cfg)
		a, err := supervision.New(cfg)
		require.NoError(t, err, name)

		err = a.Start(ctx, machine.MachineID(c.id), vmmProcess(runDir(cfg.Dir, c.id)), vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour)))
		require.Error(t, err, name)
		require.Contains(t, err.Error(), c.reason, "%s: setup: the Start failed at the step the case names, after the VMM cgroup was made", name)
		assert.NoDirExists(t, filepath.Join(vmmCgroup, c.id), "%s: the VMM cgroup is removed", name)
	}
}

// A supervisor started in the supervisors' cgroup after cgroup.kill was
// written to it, and to the VMM's cgroup, runs the Machine again: the
// supervisors' cgroup outlives micad, and an operator may end its processes
// that way (#745).
func TestCgroup_ASupervisorStartedAfterCgroupKillRuns(t *testing.T) {
	supervisors := filepath.Join("/sys/fs/cgroup", "mica-test-kill-"+strconv.Itoa(os.Getpid()))
	require.NoError(t, os.Mkdir(supervisors, 0o755), "the test creates a cgroup, which needs a writable cgroup v2 mount")
	t.Cleanup(func() { _ = os.Remove(supervisors) })

	cfg := adapterConfig(shortDir(t))
	cfg.Cgroup = supervisors
	start := func() error {
		a, err := supervision.New(cfg)
		require.NoError(t, err)
		return a.Start(ctx, "killed", vmmProcess(runDir(cfg.Dir, "killed")), vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour)))
	}
	require.NoError(t, start(), "setup: the first start")
	vmm := filepath.Join(vmmCgroup, "killed")
	for _, dir := range []string{supervisors, vmm} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o644))
	}
	require.Eventually(t, func() bool {
		for _, dir := range []string{supervisors, vmm} {
			if raw, _ := os.ReadFile(filepath.Join(dir, "cgroup.procs")); len(strings.TrimSpace(string(raw))) > 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "setup: cgroup.kill ends every process of both cgroups")

	sock := filepath.Join(cfg.Dir, "killed", "supervisor.sock")
	require.Eventually(t, func() bool {
		conn, err := net.Dial("unix", sock)
		if err == nil {
			conn.Close()
		}
		return err != nil
	}, 10*time.Second, 10*time.Millisecond, "setup: no process answers the first supervisor's socket")

	require.NoError(t, start(), "a Start after cgroup.kill runs the Machine")
	a, err := supervision.New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Terminate(ctx, "killed") })
}

// A Machine created with a cgroup runs its supervisor in "supervisor" below
// that cgroup, made under its parent, and its VMM's cgroup is "vmm" beside it;
// the three are removed once the VMM has ended. The parent is as the kubelet
// leaves a Pod's cgroup, its controllers enabled for none of its children. A
// parent that does not exist fails the start and leaves nothing.
func TestCgroup_AMachinesOwnCgroupHoldsItsSupervisorAndVMM(t *testing.T) {
	pod := filepath.Join("/sys/fs/cgroup", "mica-test-pod-"+strconv.Itoa(os.Getpid()))
	require.NoError(t, os.Mkdir(pod, 0o755), "the test creates a cgroup, which needs a writable cgroup v2 mount")
	t.Cleanup(func() { _ = os.Remove(pod) })
	enabled, err := os.ReadFile(filepath.Join(pod, "cgroup.subtree_control"))
	require.NoError(t, err)
	require.Empty(t, strings.TrimSpace(string(enabled)), "the Pod's cgroup enables no controller for its children")

	cfg := adapterConfig(shortDir(t))
	a, err := supervision.New(cfg)
	require.NoError(t, err)
	process := vmmProcess(runDir(cfg.Dir, "own"))
	process.Cgroup = "/" + filepath.Base(pod) + "/ctr-1"
	require.NoError(t, a.Start(ctx, "own", process, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour))))
	own := filepath.Join(pod, "ctr-1")
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(supervisorOf(t, "own")) + "/cgroup")
	require.NoError(t, err)
	assert.Equal(t, "0::/"+filepath.Base(pod)+"/ctr-1/supervisor", strings.TrimSpace(string(raw)))
	procs, err := os.ReadFile(filepath.Join(own, "vmm", "cgroup.procs"))
	require.NoError(t, err)
	assert.NotEmpty(t, strings.TrimSpace(string(procs)), "the VMM runs in the Machine's vmm cgroup")

	require.NoError(t, a.Terminate(ctx, "own"))
	assert.NoDirExists(t, own, "the Machine's cgroup is removed once its VMM has ended")

	process = vmmProcess(runDir(cfg.Dir, "orphan"))
	process.Cgroup = "/mica-test-absent-" + strconv.Itoa(os.Getpid()) + "/ctr-1"
	err = a.Start(ctx, "orphan", process, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour)))
	require.ErrorContains(t, err, "is not a cgroup on this host")
}

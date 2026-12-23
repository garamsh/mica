package supervision_test

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/fencing"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// podCgroup makes a cgroup with the cpu.max a kubelet would give a Pod's, and
// answers its path and the path below the hierarchy of a Machine's in it.
func podCgroup(t *testing.T, cpuMax string) (dir, machineCgroup string) {
	t.Helper()
	dir, err := os.MkdirTemp("/sys/fs/cgroup", "mica-test-pod-")
	require.NoError(t, err)
	t.Cleanup(func() { removeCgroup(t, dir) })
	setCPUMax(t, dir, cpuMax)
	return dir, "/" + filepath.Base(dir) + "/vm"
}

func setCPUMax(t *testing.T, cgroup, value string) {
	t.Helper()
	path := filepath.Join(cgroup, "cpu.max")
	require.NoError(t, os.WriteFile(path, []byte(value), 0o644))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, value, strings.TrimSpace(string(got)))
}

// startFaults starts a Machine in the Pod's cgroup whose VMM faults on memory
// its page server serves, and answers the ids of the two.
func startFaults(t *testing.T, n *node, machineCgroup string) (vmm, pageServer int) {
	t.Helper()
	for _, dev := range []string{"/dev/userfaultfd", "/dev/zero"} {
		_, err := os.Stat(dev)
		require.NoError(t, err, "the test needs a kernel with this device")
	}
	index := filepath.Join(shortDir(t), "memory.chunks")
	raw, err := json.Marshal(machine.StateIndex{SizeBytes: 64 << 20})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(index, raw, 0o444))

	proc := describe(probeBin, "faults", runDir(n.dir, "m"))
	proc.DeviceNodes = []string{"/dev/userfaultfd", "/dev/zero"}
	proc.Cgroup = machineCgroup
	proc.PageServer = &machine.PageServer{Index: index, Limits: machine.ProcessOverhead{MemoryBytes: 64 << 20, Tasks: 16, CPUs: 1}}
	require.NoError(t, n.a.Start(ctx, "m", proc, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour))))

	vmms, servers := processes(" faults "), processes("serve-memory ")
	require.Len(t, vmms, 1)
	require.Len(t, servers, 1)
	return vmms[0], servers[0]
}

func cgroupOf(t *testing.T, pid int) string {
	t.Helper()
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	require.NoError(t, err)
	return strings.TrimPrefix(strings.TrimSpace(string(raw)), "0::")
}

// faulted is how many pages the VMM of the Machine has been given.
func faulted(t *testing.T, n *node) uint64 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(runDir(n.dir, "m"), "faults"))
	if errors.Is(err, fs.ErrNotExist) || len(raw) < 8 {
		return 0
	}
	require.NoError(t, err)
	return binary.NativeEndian.Uint64(raw)
}

// A thread that faults inside the kernel with a signal pending spins there, and
// on Linux 6.18 and later nothing throttles it: it uses up the cpu.max it is
// under, and a page server under the same one never answers the fault (ADR 0226).
// The signals and the thread that uses the rest of the quota make it certain in
// seconds; on an older kernel the test passes wherever the page server is.
func TestPageServer_AnswersAVMMThatUsesUpThePodsCPULimit(t *testing.T) {
	n := newNode(t)
	pod, machineCgroup := podCgroup(t, "50000 100000")
	vmm, pageServer := startFaults(t, n, machineCgroup)

	require.Equal(t, machineCgroup+"/vmm", cgroupOf(t, vmm), "control: the VMM is under the Pod's limit")
	pages := filepath.Join(vmmCgroup+"-pages", "m")
	assert.Equal(t, strings.TrimPrefix(pages, "/sys/fs/cgroup"), cgroupOf(t, pageServer))
	for file, want := range map[string]string{"cpu.max": "100000 100000", "memory.max": strconv.Itoa(64 << 20), "pids.max": "16"} {
		got, err := os.ReadFile(filepath.Join(pages, file))
		require.NoError(t, err)
		assert.Equal(t, want, strings.TrimSpace(string(got)), file)
	}
	weight, err := os.ReadFile(filepath.Join(vmmCgroup+"-pages", "cpu.weight"))
	require.NoError(t, err)
	assert.Equal(t, "10\n", string(weight), "all page servers together yield to the node's Pods")

	last, moved := uint64(0), time.Now()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		tasks, err := os.ReadDir("/proc/" + strconv.Itoa(vmm) + "/task")
		require.NoError(t, err, "the VMM runs")
		for _, task := range tasks {
			tid, err := strconv.Atoi(task.Name())
			require.NoError(t, err)
			_ = unix.Tgkill(vmm, tid, unix.SIGURG)
		}
		if now := faulted(t, n); now != last {
			last, moved = now, time.Now()
		}
		if time.Since(moved) > 5*time.Second {
			stat, _ := os.ReadFile(filepath.Join(pod, "cpu.stat"))
			t.Fatalf("no page was served for 5 s after %d: the VMM waits for a page server that does not run\n%s", last, stat)
		}
	}
	assert.Greater(t, last, uint64(1000))
	stat, err := os.ReadFile(filepath.Join(pod, "cpu.stat"))
	require.NoError(t, err)
	assert.NotContains(t, string(stat), "nr_throttled 0\n", "control: the Pod's limit was used up")

	require.NoError(t, n.a.Terminate(ctx, "m"))
	assert.NoDirExists(t, pages)
	assert.NoDirExists(t, filepath.Join(vmmCgroup+"-ending", "m"))
	assert.NoDirExists(t, filepath.Join(pod, "vm"))
}

// A killed process that its cgroup's cpu.max holds back does not end before the
// cgroup has paid back what it overran, so Terminate takes the Machine out of
// the limit. Here one millisecond is paid back each second, and a loop beside
// the VMM keeps the cgroup overrun.
func TestTerminate_EndsAMachineWhosePodHasUsedUpItsCPULimit(t *testing.T) {
	n := newNode(t)
	startInAUsedUpPod(t, n)
	ns := namespaceOf(supervisorOf(t, "m"))

	began := time.Now()
	require.NoError(t, n.a.Terminate(ctx, "m"))
	assert.Less(t, time.Since(began), 8*time.Second)
	assert.Empty(t, members(ns))
}

// A supervisor killed before, or by its expiry, is gone for its callers while its
// VMM waits for the quota, and a later Terminate ends that VMM as fast.
func TestTerminate_EndsAVMMThatOutlivesItsSupervisorUnderAUsedUpCPULimit(t *testing.T) {
	n := newNode(t)
	vmmCgroup := startInAUsedUpPod(t, n)
	supervisor := supervisorOf(t, "m")
	ns := namespaceOf(supervisor)
	// Out of the limit the supervisor gets to its own exit, which then waits for
	// the VMM.
	require.NoError(t, os.WriteFile("/sys/fs/cgroup/cgroup.procs", []byte(strconv.Itoa(supervisor)), 0o644))
	require.NoError(t, syscall.Kill(supervisor, syscall.SIGKILL))
	require.Eventually(t, func() bool {
		live, err := n.a.Live(ctx)
		return err == nil && len(live) == 0
	}, 5*time.Second, 10*time.Millisecond, "the setup: the supervisor is gone")
	left, err := os.ReadFile(filepath.Join(vmmCgroup, "cgroup.procs"))
	require.NoError(t, err)
	require.NotEmpty(t, left, "the setup: the VMM has not ended")

	began := time.Now()
	require.NoError(t, n.a.Terminate(ctx, "m"))
	assert.Less(t, time.Since(began), 8*time.Second)
	assert.Empty(t, members(ns))
}

// startInAUsedUpPod starts a Machine in the cgroup of a Pod whose cpu.max is then
// overrun without end, and answers the VMM's cgroup.
func startInAUsedUpPod(t *testing.T, n *node) string {
	t.Helper()
	pod, machineCgroup := podCgroup(t, "max 100000")
	proc := vmmProcess(runDir(n.dir, "m"))
	proc.Cgroup = machineCgroup
	require.NoError(t, n.a.Start(ctx, "m", proc, vmmUser, fencing.BootTime(boottime(t)+int64(time.Hour))))
	untilReady(t, runDir(n.dir, "m"))

	beside := filepath.Join(pod, "beside")
	require.NoError(t, os.Mkdir(beside, 0o755))
	dir, err := os.Open(beside)
	require.NoError(t, err)
	defer dir.Close()
	loop := exec.Command("sh", "-c", "while :; do :; done")
	loop.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	require.NoError(t, loop.Start())
	t.Cleanup(func() {
		setCPUMax(t, pod, "max 100000")
		_ = loop.Process.Kill()
		_ = loop.Wait()
		removeCgroup(t, beside)
	})
	setCPUMax(t, pod, "1000 1000000")
	time.Sleep(2 * time.Second)
	return filepath.Join(pod, "vm", "vmm")
}

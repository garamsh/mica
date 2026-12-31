//go:build host_upgrade

package host_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	socket      = "/run/micad.sock"
	template    = "/etc/mica/micad.json.tmpl"
	vmmCgroup   = "/sys/fs/cgroup/mica-vmm"
	supervisors = "/sys/fs/cgroup/mica-supervisors"

	running = v1alpha2.MachineState_MACHINE_STATE_RUNNING
	paused  = v1alpha2.MachineState_MACHINE_STATE_PAUSED
	stopped = v1alpha2.MachineState_MACHINE_STATE_STOPPED

	gateway = "10.77.0.1" // micad.json.tmpl's

	// program serves the guest's /root on two ports, of which policy allows the first, and counts in
	// the memory of its VM.
	program = `httpd -p 80 -h /root; httpd -p 81 -h /root; trap 'exit 0' TERM; n=0; while :; do n=$((n+1)); echo $n >/tmp/count.next; mv /tmp/count.next /tmp/count; sleep 1 & wait $!; done`
)

// packages are what a host runs, with both VMMs, in the order apt-get is given them.
var packages = []string{"mica", "mica-guest", "mica-vmm-firecracker", "micad", "mica-vmm-cloud-hypervisor"}

var policy = &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{
	Prefix: gateway + "/32", Protocol: v1alpha2.Protocol_PROTOCOL_TCP, Ports: []*v1alpha2.PortRange{{First: 80, Last: 80}},
}}}

func TestMain(m *testing.M) {
	if os.Getenv("MICA_DISPOSABLE_MACHINE") != "1" || os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "the test installs MICA's packages on the machine: run make test-host-upgrade on one that is thrown away")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// host is this machine with the packages of a release.
type host struct {
	image, driver string
	// close closes the connection client is on.
	close   func()
	client  v1alpha2.RuntimeServiceClient
	renewal uint64
	// boots are the boot identifiers of the guests saved, by their snapshot.
	boots map[string]string
	execs int
}

// release is a version of MICA: its tag and the directory of its .deb files.
type release struct{ tag, dir string }

func releaseOf(t *testing.T, env string) release {
	t.Helper()
	f := strings.Fields(os.Getenv(env))
	require.Len(t, f, 2, "%s names a version and its packages: run make test-host-upgrade", env)
	return release{f[0], f[1]}
}

func (r release) debs(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, name := range packages {
		found, err := filepath.Glob(filepath.Join(r.dir, name+"_*.deb"))
		require.NoError(t, err)
		require.Len(t, found, 1, "the package %s of %s", name, r.tag)
		files = append(files, found[0])
	}
	return files
}

// machine is a Machine and what its guest held when it was last looked at.
type machine struct {
	id, boot, files string
	count           int
	vmm             []string
}

// The steps are docs/operations/upgrade.md's. Each is a subtest, and one that fails ends the test,
// since the next starts from what it left.
func TestUpgrade_AHostFromTheReleaseBefore(t *testing.T) {
	from, to := releaseOf(t, "UPGRADE_FROM"), releaseOf(t, "UPGRADE_TO")
	h := &host{image: os.Getenv("UPGRADE_IMAGE"), boots: map[string]string{}, close: func() {}}
	t.Cleanup(func() { h.close() })
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := run("journalctl", "--no-pager", "-u", "micad", "-u", "mica-host-check", "-n", "400")
			t.Log(out)
		}
	})
	for i, driver := range []string{"firecracker", "cloud-hypervisor"} {
		if !t.Run(driver, func(t *testing.T) { h.there(t, driver, i == 0, from, to) }) {
			t.FailNow()
		}
	}
}

// there upgrades a host whose Machines run on the driver from one release to the other, goes back and
// upgrades again.
func (h *host) there(t *testing.T, driver string, first bool, from, to release) {
	step := func(name string, run func(*testing.T)) {
		t.Helper()
		if !t.Run(name, run) {
			t.FailNow()
		}
	}
	// The VMM's version differs between the two for Cloud Hypervisor alone.
	sameVMM := driver == "firecracker"
	h.driver = driver
	var runs, held, back *machine
	var disks, snapshots []string

	step("the release before runs Machines", func(t *testing.T) {
		if first {
			h.install(t, from)
			must(t, "mica", "host", "image-cache")
			must(t, "systemctl", "start", "mica-host-check")
		}
		writeTemplate(t, driver)
		must(t, "systemctl", "enable", "micad")
		must(t, "systemctl", "restart", "micad")
		h.connect(t)
		h.renew(t)
		_, err := h.client.PullImage(t.Context(), &v1alpha2.PullImageRequest{Image: imageRef(h.image)})
		require.NoError(t, err)

		runs, held = h.start(t, "runs", true), h.start(t, "held", false)
		_, err = h.client.PauseMachine(t.Context(), &v1alpha2.PauseMachineRequest{MachineId: "held"})
		require.NoError(t, err)
		h.start(t, "stopped", true)
		h.stop(t, "stopped")
		h.start(t, "origin", false)
		h.save(t, "origin", "saved")
		disks, snapshots = h.disks(t), h.snapshots(t)
		require.Equal(t, []string{"saved"}, snapshots)
	})

	step("the packages are upgraded under them", func(t *testing.T) {
		before, holders, started := h.deadline(t), processes(t, supervisors), startedAt(t)
		h.renew(t)
		require.Equal(t, before.GetLastRenewalNumber()+1, h.deadline(t).GetLastRenewalNumber())
		h.install(t, to)
		assert.NotEqual(t, started, startedAt(t), "the package restarted micad")
		h.connect(t)
		h.requireRelease(t, to)

		assert.Equal(t, holders, processes(t, supervisors), "the supervisors are those that ran")
		after := h.deadline(t)
		assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED, after.GetPhase())
		assert.Equal(t, h.renewal, after.GetLastRenewalNumber())
		assert.Less(t, after.GetRemaining().AsDuration(), after.GetLength().AsDuration(), "the deadline went on")
		assert.Equal(t, map[string]v1alpha2.MachineState{"runs": running, "held": paused, "stopped": stopped}, h.states(t))
		assert.Equal(t, disks, h.disks(t))
		assert.Equal(t, snapshots, h.snapshots(t))
		h.requireKept(t, runs)
		h.requireKept(t, h.resumed(t, held))
	})

	step("the new release starts and restores what the one before left", func(t *testing.T) {
		version := h.driverVersion(t)
		h.renew(t)
		h.requireStarts(t, "stopped", version)
		h.restore(t, "saved", "restored")
		if !sameVMM {
			assert.NotEqual(t, version, h.inspect(t, "restored").GetVmmVersion(), "it runs in the VMM that saved it")
		}
		// The image is in the cache still.
		back = h.start(t, "new", false)
		assert.Equal(t, version, h.inspect(t, "new").GetVmmVersion())
		h.start(t, "later", false)
		h.save(t, "later", "saved-now")
		h.stop(t, "stopped")
	})

	step("going back keeps them", func(t *testing.T) {
		h.renew(t)
		holders := processes(t, supervisors)
		restored := h.look(t, "restored")
		must(t, "systemctl", "stop", "micad")
		_, err := os.Stat(socket)
		require.ErrorIs(t, err, fs.ErrNotExist)
		h.install(t, from)
		out, _ := run("systemctl", "is-active", "micad")
		require.Equal(t, "inactive\n", out, "a unit that was stopped stays stopped")
		assert.Equal(t, holders, processes(t, supervisors))
		must(t, "systemctl", "start", "micad")
		h.connect(t)
		h.requireRelease(t, from)
		assert.Equal(t, h.renewal, h.deadline(t).GetLastRenewalNumber())
		assert.Equal(t, map[string]v1alpha2.MachineState{"runs": running, "held": running, "restored": running, "new": running, "stopped": stopped}, h.states(t))
		for _, m := range []*machine{runs, held, restored, back} {
			h.requireKept(t, m)
		}
		h.requireStarts(t, "stopped", h.driverVersion(t))
		assert.Equal(t, []string{"saved", "saved-now"}, h.snapshots(t))
		if sameVMM {
			h.restore(t, "saved-now", "woken")
			h.discard(t, "woken")
		} else {
			_, err := h.client.RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: "woken", RequestId: h.driver + "-restore-woken-back", SnapshotId: "saved-now"})
			require.Error(t, err)
			assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err))
			assert.ErrorContains(t, err, "was made by")
		}
	})

	step("upgrading again keeps them", func(t *testing.T) {
		h.renew(t)
		h.install(t, to)
		h.connect(t)
		h.requireRelease(t, to)
		for _, m := range []*machine{runs, held, back} {
			h.requireKept(t, m)
		}
		h.restore(t, "saved-now", "woken-again")
	})

	step("removing the packages leaves the Machines running", func(t *testing.T) {
		h.renew(t)
		must(t, "apt-get", append([]string{"remove", "-y"}, packages...)...)
		for _, m := range []*machine{runs, held, back} {
			assert.Equal(t, m.vmm, processes(t, filepath.Join(vmmCgroup, m.id)))
		}
		h.install(t, from)
		must(t, "systemctl", "enable", "--now", "micad")
		h.connect(t)
		h.requireKept(t, runs)

		for id := range h.states(t) {
			h.discard(t, id)
		}
		for _, id := range h.snapshots(t) {
			_, err := h.client.DeleteSnapshot(t.Context(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: id})
			require.NoError(t, err)
		}
		for _, id := range h.disks(t) {
			_, err := h.client.DeleteDisk(t.Context(), &v1alpha2.DeleteDiskRequest{DiskId: id})
			require.NoError(t, err)
		}
	})
}

// writeTemplate is install.md's step "Write micad's template", with the section of Cloud Hypervisor
// in the place of Firecracker's as the step before it says.
func writeTemplate(t *testing.T, driver string) {
	t.Helper()
	raw, err := os.ReadFile("/usr/share/mica/micad.json.tmpl")
	require.NoError(t, err)
	text := string(raw)
	if driver != "firecracker" {
		text = strings.NewReplacer(`"driver": "firecracker"`, `"driver": "`+driver+`"`, `"firecracker": {`, `"cloud_hypervisor": {`, ".vmm.firecracker.", ".vmm.cloud_hypervisor.").Replace(text)
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(template), 0o755))
	require.NoError(t, os.WriteFile(template, []byte(text), 0o600))
}

func (h *host) install(t *testing.T, r release) {
	t.Helper()
	must(t, "apt-get", append([]string{"install", "-y", "--no-install-recommends", "--allow-downgrades"}, r.debs(t)...)...)
}

// connect waits for the socket, which micad makes once it has settled its Machines.
func (h *host) connect(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := runtimeapi.Dial(ctx, socket)
		cancel()
		if err == nil {
			h.close()
			h.close = func() { _ = conn.Close() }
			h.client = v1alpha2.NewRuntimeServiceClient(conn)
			return
		}
		require.True(t, time.Now().Before(end), "micad does not serve %s: %v", socket, err)
	}
}

// requireRelease requires that the micad that runs is the release's.
func (h *host) requireRelease(t *testing.T, r release) {
	t.Helper()
	installed := must(t, "dpkg-query", "--show", "--showformat=${Version}", "micad")
	assert.Equal(t, strings.TrimPrefix(r.tag, "v"), installed)
	pid := strings.TrimSpace(must(t, "systemctl", "show", "--property=MainPID", "--value", "micad"))
	program, err := os.Readlink("/proc/" + pid + "/exe")
	require.NoError(t, err)
	assert.Equal(t, "/usr/bin/micad", program, "the micad that runs is the file installed, not one replaced")
}

func startedAt(t *testing.T) string {
	t.Helper()
	return must(t, "systemctl", "show", "--property=ExecMainStartTimestampMonotonic", "micad")
}

// processes are those in the cgroup and the ones below it, in order.
func processes(t *testing.T, cgroup string) []string {
	t.Helper()
	var pids []string
	require.NoError(t, filepath.WalkDir(cgroup, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return err
		}
		raw, err := os.ReadFile(path)
		pids = append(pids, strings.Fields(string(raw))...)
		return err
	}))
	slices.Sort(pids)
	require.NotEmpty(t, pids, "%s holds processes", cgroup)
	return pids
}

func (h *host) renew(t *testing.T) {
	t.Helper()
	h.renewal++
	_, err := h.client.RenewDeadline(t.Context(), &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Hour), RenewalNumber: h.renewal})
	require.NoError(t, err)
}

func (h *host) deadline(t *testing.T) *v1alpha2.DeadlineStatus {
	t.Helper()
	got, err := h.client.InspectDeadline(t.Context(), &v1alpha2.InspectDeadlineRequest{})
	require.NoError(t, err)
	return got.GetStatus()
}

func (h *host) driverVersion(t *testing.T) string {
	t.Helper()
	got, err := h.client.GetRuntimeInfo(t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, got.GetDrivers(), 1)
	return got.GetDrivers()[0].GetDriver().GetVersion()
}

func (h *host) states(t *testing.T) map[string]v1alpha2.MachineState {
	t.Helper()
	got, err := h.client.ListMachines(t.Context(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	states := map[string]v1alpha2.MachineState{}
	for _, m := range got.GetMachines() {
		states[m.GetId()] = m.GetState()
	}
	return states
}

func (h *host) disks(t *testing.T) []string {
	t.Helper()
	got, err := h.client.ListDisks(t.Context(), &v1alpha2.ListDisksRequest{})
	require.NoError(t, err)
	var ids []string
	for _, d := range got.GetDisks() {
		ids = append(ids, d.GetId())
	}
	slices.Sort(ids)
	return ids
}

func (h *host) snapshots(t *testing.T) []string {
	t.Helper()
	got, err := h.client.ListSnapshots(t.Context(), &v1alpha2.ListSnapshotsRequest{})
	require.NoError(t, err)
	var ids []string
	for _, s := range got.GetSnapshots() {
		ids = append(ids, s.GetId())
	}
	slices.Sort(ids)
	return ids
}

func (h *host) inspect(t *testing.T, id string) *v1alpha2.Machine {
	t.Helper()
	got, err := h.client.InspectMachine(t.Context(), &v1alpha2.InspectMachineRequest{MachineId: id})
	require.NoError(t, err)
	return got.GetMachine()
}

func imageRef(name string) *v1alpha2.ImageRef {
	repository, digest, _ := strings.Cut(name, "@")
	return &v1alpha2.ImageRef{Repository: repository, Digest: digest}
}

// start makes a Machine, with a disk of its own beside its root disk where disk says so, starts it and
// has it write a file on each. A snapshot copies no such disk, so one that is saved has none.
func (h *host) start(t *testing.T, id string, disk bool) *machine {
	t.Helper()
	var disks []*v1alpha2.DiskAttachment
	write := "echo root >/root/file"
	if disk {
		_, err := h.client.CreateDisk(t.Context(), &v1alpha2.CreateDiskRequest{DiskId: id, RequestId: h.driver + "-disk-" + id, SizeBytes: 64 << 20, Filesystem: v1alpha2.Filesystem_FILESYSTEM_EXT4})
		require.NoError(t, err)
		disks, write = []*v1alpha2.DiskAttachment{{DiskId: id, MountPath: "/data"}}, write+"; echo disk >/data/file"
	}
	_, err := h.client.CreateMachine(t.Context(), &v1alpha2.CreateMachineRequest{
		MachineId: id, RequestId: h.driver + "-create-" + id, ImageDigest: imageRef(h.image).GetDigest(),
		Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 256 << 20}, RootDiskBytes: 1 << 30,
		Disks: disks, NetworkPolicy: policy,
		Command: []string{"/bin/sh", "-c", program},
	})
	require.NoError(t, err)
	_, err = h.client.StartMachine(t.Context(), &v1alpha2.StartMachineRequest{MachineId: id})
	require.NoError(t, err)
	h.sh(t, id, write+"; sync; until [ -s /tmp/count ]; do sleep 0.2; done")
	return h.look(t, id)
}

func (h *host) look(t *testing.T, id string) *machine {
	t.Helper()
	return &machine{id: id, boot: h.boot(t, id), files: h.files(t, id), count: h.count(t, id), vmm: processes(t, filepath.Join(vmmCgroup, id))}
}

func (h *host) boot(t *testing.T, id string) string {
	t.Helper()
	return h.sh(t, id, "cat /proc/sys/kernel/random/boot_id")
}

func (h *host) count(t *testing.T, id string) int {
	t.Helper()
	var n int
	_, err := fmt.Sscan(h.sh(t, id, "cat /tmp/count"), &n)
	require.NoError(t, err)
	return n
}

// requireKept requires that the Machine runs in the VMM it ran in, with its memory and its disks.
func (h *host) requireKept(t *testing.T, m *machine) {
	t.Helper()
	assert.Equal(t, m.vmm, processes(t, filepath.Join(vmmCgroup, m.id)), "the VMM is the one that ran")
	assert.Equal(t, m.boot, h.boot(t, m.id), "the guest was not booted again")
	assert.Equal(t, m.files, h.files(t, m.id))
	h.requireNetwork(t, m.id)
	h.sh(t, m.id, fmt.Sprintf("i=0; until [ $(cat /tmp/count) -gt %d ]; do i=$((i+1)); [ $i -lt 100 ]; sleep 0.2; done", m.count))
	m.count = h.count(t, m.id)
	require.False(t, t.Failed(), "%s is not what it was", m.id)
}

func (h *host) files(t *testing.T, id string) string {
	t.Helper()
	return h.sh(t, id, "cat /root/file; [ ! -d /data ] || cat /data/file")
}

func (h *host) resumed(t *testing.T, m *machine) *machine {
	t.Helper()
	_, err := h.client.ResumeMachine(t.Context(), &v1alpha2.ResumeMachineRequest{MachineId: m.id})
	require.NoError(t, err)
	return m
}

// requireNetwork requires that the host reaches the guest on the port its policy allows and on no other.
func (h *host) requireNetwork(t *testing.T, id string) {
	t.Helper()
	addresses := h.inspect(t, id).GetAddresses()
	require.Len(t, addresses, 1)
	client := &http.Client{Timeout: 4 * time.Second}
	got, err := client.Get("http://" + addresses[0] + "/file")
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	require.NoError(t, got.Body.Close())
	assert.Equal(t, "root\n", string(body))
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort(addresses[0], "81"), 2*time.Second)
	if err == nil {
		_ = conn.Close()
	}
	assert.Error(t, err, "the policy allows no other port")
}

// requireStarts starts a Stopped Machine, which boots with its files in the VMM the node starts now.
func (h *host) requireStarts(t *testing.T, id, version string) {
	t.Helper()
	_, err := h.client.StartMachine(t.Context(), &v1alpha2.StartMachineRequest{MachineId: id})
	require.NoError(t, err)
	assert.Equal(t, "root\ndisk\n", h.files(t, id))
	assert.Equal(t, version, h.inspect(t, id).GetVmmVersion())
}

func (h *host) stop(t *testing.T, id string) {
	t.Helper()
	_, err := h.client.StopMachine(t.Context(), &v1alpha2.StopMachineRequest{MachineId: id, GracePeriod: durationpb.New(10 * time.Second)})
	require.NoError(t, err)
}

func (h *host) discard(t *testing.T, id string) {
	t.Helper()
	if h.states(t)[id] != stopped {
		h.stop(t, id)
	}
	_, err := h.client.DeleteMachine(t.Context(), &v1alpha2.DeleteMachineRequest{MachineId: id})
	require.NoError(t, err)
}

// save snapshots the Machine and deletes it.
func (h *host) save(t *testing.T, id, snapshot string) {
	t.Helper()
	h.boots[snapshot] = h.boot(t, id)
	_, err := h.client.PauseMachine(t.Context(), &v1alpha2.PauseMachineRequest{MachineId: id})
	require.NoError(t, err)
	_, err = h.client.SnapshotMachine(t.Context(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snapshot, RequestId: h.driver + "-snapshot-" + snapshot, MachineId: id})
	require.NoError(t, err)
	h.discard(t, id)
}

// restore restores the snapshot of a Machine without a disk of its own.
func (h *host) restore(t *testing.T, snapshot, id string) {
	t.Helper()
	_, err := h.client.RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: h.driver + "-restore-" + id, SnapshotId: snapshot, NetworkPolicy: policy})
	require.NoError(t, err)
	assert.Equal(t, h.boots[snapshot], h.boot(t, id), "the guest was not booted again")
	assert.Equal(t, "root\n", h.files(t, id))
	h.requireNetwork(t, id)
}

// sh runs a script in the Machine's guest.
func (h *host) sh(t *testing.T, id, script string) string {
	t.Helper()
	h.execs++
	name := fmt.Sprintf("exec-%d", h.execs)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	got, err := h.client.Exec(ctx, &v1alpha2.ExecRequest{ExecId: name, RequestId: name, MachineId: id, Command: []string{"/bin/sh", "-ec", script}})
	require.NoError(t, err)
	require.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_STARTED, got.GetRecord().GetStatus(), got.GetRecord().GetReason())
	var out strings.Builder
	record, err := v1alpha2.ReadExecOutput(ctx, h.client, id, name, 0, func(c *v1alpha2.OutputChunk) error {
		out.Write(c.GetData())
		return nil
	})
	require.NoError(t, err, "%s: %q", script, out.String())
	require.Equal(t, int32(0), record.GetExitCode(), "%s: %q %s", script, out.String(), record.GetReason())
	return out.String()
}

func run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func must(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run(name, args...)
	require.NoError(t, err, "%s %s: %s", name, strings.Join(args, " "), out)
	return out
}

package runtimeapitest

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// ExecDefaults checks how an exec runs as the Machine's entrypoint is run (RA-114, and RA-101's
// environment, working directory and user), with the programs Config.ExecPrefix reaches: the
// environment is the image's, then the Machine's, then the request's, later layers winning by
// name; an empty working directory and user are the Machine's, and a request's replaces them; a
// user that does not resolve in the guest is not found; and the same exec identifier with another
// user is a conflict.
func ExecDefaults(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotEmpty(t, cfg.ImageEnv, "Config.ImageEnv is required")
	r.arm()
	name := slices.Sorted(maps.Keys(cfg.ImageEnv))[0]

	plain := r.name("conf-exec-image")
	r.create(plain)
	r.start(plain)
	assert.Equal(t, cfg.ImageEnv[name]+"\n", r.execOutput(plain, r.execRequest(plain, r.name("getenv"), r.program("getenv", name))),
		"a Machine that sets no environment runs an exec with the image's")

	id := r.name("conf-exec-machine")
	req := r.request(id)
	req.Env = []*v1alpha2.EnvVar{{Name: name, Value: "from-machine"}, {Name: "CONF_MACHINE", Value: "from-machine"}, {Name: "CONF_REQUEST", Value: "from-machine"}}
	req.WorkingDir = "/tmp"
	req.User = "1000:1000"
	_, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s", id)
	t.Cleanup(func() { r.remove(id) })
	r.start(id)

	getenv := func(variable string, env map[string]string) string {
		exec := r.execRequest(id, r.name("getenv"), r.program("getenv", variable))
		exec.Env = env
		return r.execOutput(id, exec)
	}
	assert.Equal(t, "from-machine\n", getenv(name, nil), "the Machine's environment over the image's")
	assert.Equal(t, "from-machine\n", getenv("CONF_MACHINE", map[string]string{"CONF_OTHER": "x"}), "a request's environment keeps the Machine's names it does not set")
	assert.Equal(t, "from-request\n", getenv("CONF_REQUEST", map[string]string{"CONF_REQUEST": "from-request"}), "the request's environment over the Machine's")

	assert.Equal(t, "/tmp\n", r.execOutput(id, r.execRequest(id, r.name("cwd"), r.program("cwd"))), "an empty working directory is the Machine's")
	cwd := r.execRequest(id, r.name("cwd"), r.program("cwd"))
	cwd.WorkingDir = "/"
	assert.Equal(t, "/\n", r.execOutput(id, cwd), "a request's working directory replaces the Machine's")

	assert.Equal(t, "uid=1000 gid=1000\n", r.execOutput(id, r.execRequest(id, r.name("id"), r.program("id"))), "an empty user is the Machine's")
	as := r.execRequest(id, r.name("id"), r.program("id"))
	as.User = "2000:3000"
	assert.Equal(t, "uid=2000 gid=3000\n", r.execOutput(id, as), "a request's user replaces the Machine's")
	other := r.execRequest(id, as.GetExecId(), as.GetCommand())
	other.User = "0:0"
	_, err = r.c.Exec(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same exec identifier and request ID with another user")

	unknown := r.execRequest(id, r.name("no-user"), r.program("id"))
	unknown.User = "conformance-no-such-user"
	_, err = r.c.Exec(r.ctx(), unknown)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "an exec as a user that does not resolve in the guest")
}

// execOutput runs the exec, requires it to exit 0, and answers its output.
func (r *run) execOutput(id string, req *v1alpha2.ExecRequest) string {
	r.t.Helper()
	_, err := r.c.Exec(r.ctx(), req)
	require.NoError(r.t, err, "exec %v", req.GetCommand())
	out, _, record := r.readExec(id, req.GetExecId())
	require.Equal(r.t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String(), "exec %v: %s", req.GetCommand(), record.GetReason())
	require.Zero(r.t, record.GetExitCode(), "exec %v exits 0", req.GetCommand())
	return string(out)
}

// PullDockerImage checks that a pull takes a Docker image manifest v2 schema 2 image as an OCI
// one and fails a Docker schema 1 manifest (RA-130): the first is listed by the digest the pull
// named and removed, the second lists nothing.
func PullDockerImage(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.NotNil(t, cfg.PullDockerImage, "Config.PullDockerImage is required")
	require.NotNil(t, cfg.PullSchema1Image, "Config.PullSchema1Image is required")
	ref := cfg.PullDockerImage
	require.Nil(t, r.image(ref.GetDigest()), "the setup: Config.PullDockerImage is an image the node does not hold")
	_, err := r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: ref})
	require.NoError(t, err, "pull a Docker v2 schema 2 image")
	t.Cleanup(func() { _, _ = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()}) })
	pulled := r.image(ref.GetDigest())
	require.NotNil(t, pulled, "the pull lists the image by the digest it named")
	assert.Positive(t, pulled.GetSizeBytes())
	_, err = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: ref.GetDigest()})
	require.NoError(t, err, "remove the image pulled")

	_, err = r.c.PullImage(r.ctx(), &v1alpha2.PullImageRequest{Image: cfg.PullSchema1Image})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "pull a Docker schema 1 manifest")
	assert.Nil(t, r.image(cfg.PullSchema1Image.GetDigest()), "a failed pull lists nothing")
}

// RunningDisks checks attach and detach on a Running Machine, where the guest takes part (RA-67):
// with the hotplug capability a disk attaches to a Running Machine and detaches from it, each
// repeat succeeding; a Paused Machine's attach and detach are a failed precondition, the disk
// staying where it was.
func RunningDisks(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-run-disk")
	r.create(id)
	r.start(id)
	disk := r.name("conf-run-disk-d")
	r.createDisk(disk, 16<<20)
	attach := &v1alpha2.AttachDiskRequest{MachineId: id, Disk: &v1alpha2.DiskAttachment{DiskId: disk}}
	if !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		_, err := r.c.AttachDisk(r.ctx(), attach)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "attach to a Running Machine without the hotplug capability")
		assert.Empty(t, r.disk(disk).GetHolderMachineId(), "a refused attach changes nothing")
		return
	}
	for range 2 {
		resp, err := r.c.AttachDisk(r.ctx(), attach)
		require.NoError(t, err, "attach to a Running Machine, and attach again")
		require.Len(t, resp.GetMachine().GetDisks(), 1)
		assert.Equal(t, disk, resp.GetMachine().GetDisks()[0].GetDiskId())
	}
	assert.Equal(t, id, r.disk(disk).GetHolderMachineId())
	_, err := r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: id})
	require.NoError(t, err, "pause")
	_, err = r.c.DetachDisk(r.ctx(), &v1alpha2.DetachDiskRequest{MachineId: id, DiskId: disk})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "detach from a Paused Machine")
	assert.Equal(t, id, r.disk(disk).GetHolderMachineId(), "a refused detach leaves the disk attached")
	second := r.name("conf-run-disk-e")
	r.createDisk(second, 16<<20)
	_, err = r.c.AttachDisk(r.ctx(), &v1alpha2.AttachDiskRequest{MachineId: id, Disk: &v1alpha2.DiskAttachment{DiskId: second}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "attach to a Paused Machine")
	assert.Empty(t, r.disk(second).GetHolderMachineId(), "a refused attach changes nothing")
	_, err = r.c.ResumeMachine(r.ctx(), &v1alpha2.ResumeMachineRequest{MachineId: id})
	require.NoError(t, err, "resume")

	for range 2 {
		resp, err := r.c.DetachDisk(r.ctx(), &v1alpha2.DetachDiskRequest{MachineId: id, DiskId: disk})
		require.NoError(t, err, "detach from a Running Machine, and detach again")
		assert.Empty(t, resp.GetMachine().GetDisks())
	}
	assert.Empty(t, r.disk(disk).GetHolderMachineId(), "a detached disk has no holder")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "an attach and a detach")
}

// SnapshotDisks checks that a snapshot and a restore carry the Machine's disks (RA-68): the
// snapshot lists each disk with its read-only flag and size; a restore while the origin still
// holds a disk is a failed precondition naming it, with nothing created; once the origin is
// deleted the restore takes exactly those disks; and, with the disk resize capability, a disk
// whose size changed since the snapshot fails a later restore the same way.
func SnapshotDisks(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) || !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		return // Snapshots and Disks check the refusals without either capability.
	}
	disk := r.name("conf-snap-disk")
	r.createDisk(disk, 16<<20)
	origin := r.name("conf-snap-disk-src")
	req := r.request(origin)
	req.Disks = []*v1alpha2.DiskAttachment{{DiskId: disk, ReadOnly: true}}
	_, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s with a disk", origin)
	t.Cleanup(func() { r.remove(origin) })
	r.start(origin)
	_, err = r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: origin})
	require.NoError(t, err, "pause")
	snap := r.name("conf-snap-disk-s")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: origin})
	require.NoError(t, err, "snapshot a Paused Machine with a disk")
	t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })
	list, err := r.c.ListSnapshots(r.ctx(), &v1alpha2.ListSnapshotsRequest{})
	require.NoError(t, err)
	i := slices.IndexFunc(list.GetSnapshots(), func(s *v1alpha2.Snapshot) bool { return s.GetId() == snap })
	require.GreaterOrEqual(t, i, 0, "List snapshots reports the snapshot")
	disks := list.GetSnapshots()[i].GetDisks()
	require.Len(t, disks, 1, "the snapshot records the Machine's disk")
	assert.Equal(t, disk, disks[0].GetDiskId())
	assert.True(t, disks[0].GetReadOnly(), "the read-only flag")
	assert.Equal(t, uint64(16<<20), disks[0].GetSizeBytes(), "the disk's size")

	restored := r.name("conf-snap-disk-dst")
	restore := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap}
	_, err = r.c.RestoreMachine(r.ctx(), restore)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a restore while the origin holds the disk")
	assert.Contains(t, err.Error(), disk, "the reason names the disk")
	r.absent(restored, "a restore refused for a held disk")

	r.remove(origin)
	resp, err := r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "restore once the origin released the disk")
	t.Cleanup(func() { r.remove(restored) })
	require.Len(t, resp.GetMachine().GetDisks(), 1, "the restored Machine has exactly the snapshot's disks")
	assert.Equal(t, disk, resp.GetMachine().GetDisks()[0].GetDiskId())
	assert.True(t, resp.GetMachine().GetDisks()[0].GetReadOnly())
	assert.Equal(t, restored, r.disk(disk).GetHolderMachineId(), "the restored Machine holds the disk")
	r.remove(restored)

	if r.capable(v1alpha2.Capability_CAPABILITY_DISK_RESIZE) {
		_, err = r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: disk, SizeBytes: 32 << 20})
		require.NoError(t, err, "grow the disk after the snapshot")
		again := r.name("conf-snap-disk-dst")
		_, err = r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: again, RequestId: "req-" + again, SnapshotId: snap})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a restore over a disk of another size")
		assert.Contains(t, err.Error(), disk, "the reason names the disk")
		r.absent(again, "a restore refused for a changed disk")
	}
}

// RestorePolicy checks that a snapshot carries no network policy (RA-85): the restored Machine is
// under the policy its Restore names, an empty one where it names none, and, on a node that gives
// Machines addresses, has an address of its own.
func RestorePolicy(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return // Snapshots checks the refusal.
	}
	origin := r.name("conf-snap-pol-src")
	req := r.request(origin)
	req.NetworkPolicy = &v1alpha2.NetworkPolicy{Egress: []*v1alpha2.NetworkRule{{Prefix: "192.0.2.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP}}}
	_, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s under a policy", origin)
	t.Cleanup(func() { r.remove(origin) })
	running := r.start(origin)
	snap := r.name("conf-snap-pol")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: origin})
	require.NoError(t, err, "snapshot")
	t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })

	named := &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{Prefix: "198.51.100.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_UDP, Ports: []*v1alpha2.PortRange{{First: 53, Last: 53}}}}}
	for _, tc := range []struct {
		name   string
		policy *v1alpha2.NetworkPolicy
	}{{"another policy", named}, {"no policy", nil}} {
		restored := r.name("conf-snap-pol-dst")
		_, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap, NetworkPolicy: tc.policy})
		require.NoError(t, err, "restore under %s", tc.name)
		got := r.inspect(restored)
		assert.Equal(t, describePolicy(tc.policy), describePolicy(got.GetNetworkPolicy()), "a restore under %s is under it, not the origin's", tc.name)
		for _, a := range got.GetAddresses() {
			assert.NotContains(t, running.GetAddresses(), a, "a restored Machine has a new address")
		}
		r.remove(restored)
	}
}

// describePolicy renders a policy's rules, an absent policy as an empty one.
func describePolicy(p *v1alpha2.NetworkPolicy) string {
	var b strings.Builder
	for _, side := range []struct {
		name  string
		rules []*v1alpha2.NetworkRule
	}{{"egress", p.GetEgress()}, {"ingress", p.GetIngress()}} {
		for _, rule := range side.rules {
			b.WriteString(side.name + " " + rule.GetPrefix() + " " + rule.GetProtocol().String())
			for _, ports := range rule.GetPorts() {
				fmt.Fprintf(&b, " %d-%d", ports.GetFirst(), ports.GetLast())
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

// HostDirectory checks a Machine's host directory (RA-47). On a node that reports no
// CAPABILITY_HOST_DIRECTORY a Create naming one is a failed precondition. On one that does, a
// path that is relative, not clean or / is invalid; Config.HostDirectory is given to a Machine,
// which reports it with its owner, a user other than root; a second Machine naming it is a
// conflict that names the first; and, with the snapshot capability, a snapshot of the Machine is
// a failed precondition.
func HostDirectory(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	mount := "/mnt/conformance-host"
	if !r.capable(v1alpha2.Capability_CAPABILITY_HOST_DIRECTORY) {
		req := r.request(r.name("conf-hostdir"))
		req.HostDirectory = &v1alpha2.HostDirectory{Path: "/srv/conformance", MountPath: mount}
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a host directory on a node that allows none")
		r.absent(req.GetMachineId(), "a refused host directory")
		return
	}
	require.NotEmpty(t, cfg.HostDirectory, "Config.HostDirectory is required on a node with CAPABILITY_HOST_DIRECTORY")
	for _, bad := range []string{"conformance/relative", cfg.HostDirectory + "/./x", "/"} {
		req := r.request(r.name("conf-hostdir-bad"))
		req.HostDirectory = &v1alpha2.HostDirectory{Path: bad, MountPath: mount}
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the host directory "+bad)
		r.absent(req.GetMachineId(), "a refused host directory")
	}

	id := r.name("conf-hostdir")
	req := r.request(id)
	req.HostDirectory = &v1alpha2.HostDirectory{Path: cfg.HostDirectory, MountPath: mount}
	resp, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s with the host directory", id)
	t.Cleanup(func() { r.remove(id) })
	for _, got := range []*v1alpha2.Machine{resp.GetMachine(), r.inspect(id)} {
		require.NotNil(t, got.GetHostDirectory(), "the Machine reports its host directory")
		assert.Equal(t, cfg.HostDirectory, got.GetHostDirectory().GetPath())
		assert.Equal(t, mount, got.GetHostDirectory().GetMountPath())
		assert.NotZero(t, got.GetHostDirectory().GetUid(), "the owner, a user other than root")
	}

	second := r.request(r.name("conf-hostdir-2"))
	second.HostDirectory = &v1alpha2.HostDirectory{Path: cfg.HostDirectory, MountPath: mount}
	_, err = r.c.CreateMachine(r.ctx(), second)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "a directory another Machine holds")
	assert.Contains(t, err.Error(), id, "the conflict names the Machine")
	r.absent(second.GetMachineId(), "a refused host directory")

	if r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		r.start(id)
		snap := r.name("conf-hostdir-snap")
		_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: id})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a snapshot of a Machine with a host directory")
		r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a refused snapshot")
	}
}

package runtimeapitest

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// MachineIdentifier checks the form of a Machine identifier (RA-12): Create Machine refuses as
// invalid one that is empty, "." or "..", holds a "/" or a NUL, makes a root disk name that is
// not a disk identifier, or is longer than 250 bytes, and makes nothing; 250 bytes are accepted.
func MachineIdentifier(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	bad := []string{"", ".", "..", "a/b", "/a", "a\x00b", "tmp", "tmp-" + r.name("x"), strings.Repeat("m", 251)}
	for _, id := range bad {
		_, err := r.c.CreateMachine(r.ctx(), r.request(id))
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create "+quote(id))
	}
	list, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	for _, m := range list.GetMachines() {
		assert.NotContains(t, bad, m.GetId(), "a refused create makes no Machine")
	}

	longest := r.name("rat-id")
	longest += strings.Repeat("m", 250-len(longest))
	r.create(longest)
	r.state(longest, v1alpha2.MachineState_MACHINE_STATE_CREATED, "a create of 250 bytes")
}

func quote(id string) string {
	if len(id) > 20 {
		return fmt.Sprintf("an identifier of %d bytes", len(id))
	}
	return strconv.Quote(id)
}

// CreateRepeat checks the request ID of Create Machine (RA-11, RA-14, RA-27): a repeat with the
// same identifier, request ID and parameters returns the original outcome, and the identifier
// under another request ID or other parameters is a conflict that changes nothing. A Machine is
// created Created and not booted (RA-22, RA-46).
func CreateRepeat(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	id := r.name("rat-repeat")
	created := r.create(id)
	assert.Equal(t, id, created.GetId())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_CREATED.String(), created.GetState().String())
	assert.Equal(t, cfg.ImageDigest, created.GetImageDigest())

	again, err := r.c.CreateMachine(r.ctx(), r.request(id))
	require.NoError(t, err, "the same request again")
	assert.Equal(t, id, again.GetMachine().GetId())
	assert.Equal(t, created.GetRootDiskBytes(), again.GetMachine().GetRootDiskBytes())

	other := r.request(id)
	other.RequestId = "other-" + id
	_, err = r.c.CreateMachine(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the identifier under another request ID")

	bigger := r.request(id)
	bigger.RootDiskBytes *= 2
	_, err = r.c.CreateMachine(r.ctx(), bigger)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same request ID with another root disk size")

	now := r.inspect(id)
	assert.Equal(t, created.GetRootDiskBytes(), now.GetRootDiskBytes(), "a conflict changes nothing")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_CREATED.String(), now.GetState().String())
}

// Lifecycle checks the state-targeting calls (RA-15) through the Machine states (RA-22 to RA-25):
// Start (RA-28), Pause (RA-30), Resume (RA-31), Stop (RA-29) and Delete Machine (RA-34), each
// refused as a failed precondition from a state it does not apply to and a success with no change
// when repeated; a call on an absent Machine is not found; Inspect and List report the Machine with
// its image and the Driver in service (RA-88, RA-89), and reading changes nothing (RA-21).
func Lifecycle(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("rat-life")
	r.create(id)
	driver := r.info().GetDrivers()[0].GetDriver()

	absent := r.name("rat-absent")
	_, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: absent})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "start an absent Machine")
	_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: absent})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "inspect an absent Machine")
	_, err = r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: absent})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "pause an absent Machine")

	stopped := r.stop(id)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_CREATED.String(), stopped.GetState().String(), "a stop of a Created Machine succeeds and changes nothing")
	_, err = r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "pause a Created Machine")
	_, err = r.c.ResumeMachine(r.ctx(), &v1alpha2.ResumeMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "resume a Created Machine")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_CREATED, "refused calls")
	assert.Empty(t, r.inspect(id).GetVmmVersion(), "a Created Machine runs in no VMM")

	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), r.start(id).GetState().String(), "start")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), r.start(id).GetState().String(), "a repeated start succeeds")
	running := r.inspect(id)
	assert.Equal(t, cfg.ImageDigest, running.GetImageDigest())
	assert.Equal(t, driver.GetName(), running.GetDriver().GetName(), "the Driver in service")
	assert.Equal(t, driver.GetVersion(), running.GetDriver().GetVersion(), "the Driver in service")
	assert.Regexp(t, sha256Hex, running.GetKernelDigest(), "the digest of the kernel the guest booted")
	if r.info().GetRelease() >= 15 {
		assert.Equal(t, driver.GetVersion(), running.GetVmmVersion(), "a Machine just started runs in the VMM of the Driver in service")
	}
	assert.True(t, proto.Equal(running, r.inspect(id)), "a read changes nothing")

	_, err = r.c.DeleteMachine(r.ctx(), &v1alpha2.DeleteMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "delete a Running Machine")
	_, err = r.c.ResumeMachine(r.ctx(), &v1alpha2.ResumeMachineRequest{MachineId: id})
	require.NoError(t, err, "a resume of a Running Machine succeeds")

	for range 2 {
		resp, err := r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: id})
		require.NoError(t, err, "pause, and pause again")
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED.String(), resp.GetMachine().GetState().String())
	}
	_, err = r.c.DeleteMachine(r.ctx(), &v1alpha2.DeleteMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "delete a Paused Machine")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_PAUSED, "a refused delete")
	resumed, err := r.c.ResumeMachine(r.ctx(), &v1alpha2.ResumeMachineRequest{MachineId: id})
	require.NoError(t, err, "resume")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), resumed.GetMachine().GetState().String())

	list, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	i := slices.IndexFunc(list.GetMachines(), func(m *v1alpha2.Machine) bool { return m.GetId() == id })
	require.GreaterOrEqual(t, i, 0, "List reports the Machine")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), list.GetMachines()[i].GetState().String())
	assert.Equal(t, cfg.ImageDigest, list.GetMachines()[i].GetImageDigest())
	assert.Equal(t, running.GetVmmVersion(), list.GetMachines()[i].GetVmmVersion(), "List and Inspect report one VMM")

	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED.String(), r.stop(id).GetState().String(), "stop")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED.String(), r.stop(id).GetState().String(), "a repeated stop succeeds")
	assert.Empty(t, r.inspect(id).GetVmmVersion(), "a Stopped Machine runs in no VMM")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), r.start(id).GetState().String(), "a start from Stopped")
	r.stop(id)

	for range 2 {
		_, err = r.c.DeleteMachine(r.ctx(), &v1alpha2.DeleteMachineRequest{MachineId: id})
		require.NoError(t, err, "delete, and delete again")
	}
	_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "inspect a deleted Machine")
}

// Cgroup checks the cgroup of Create Machine (RA-161): a path from the cgroup v2 root or the
// systemd form is taken and reported back as it was given, any other text is refused as invalid
// and makes nothing, and another cgroup under the same request ID is a conflict. A Machine
// created with none reports none, and a Machine whose VMM has not ended on its own reports no
// entrypoint end (RA-162). Whether the VMM runs in the cgroup is not seen through the API, so the
// daemon's own tests and e2e/ check it.
func Cgroup(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	for _, bad := range []string{"relative/path", "/a/../b", "/a//b", "/a/", "kubepods.slice", "kubepods:cri-containerd:c1", "a--b.slice:cri:c1", "-a.slice:cri:c1", "a.slice:cri:", "a.slice::c1:x", "/a\x00b"} {
		id := r.name("rat-cgroup-bad")
		req := r.request(id)
		req.Cgroup = bad
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create with cgroup "+strconv.Quote(bad))
		_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a refused create makes no Machine")
	}

	for _, good := range []string{"/kubepods/burstable/pod1234/c1", "kubepods-burstable-pod1234.slice:cri-containerd:c1"} {
		id := r.name("rat-cgroup")
		req := r.request(id)
		req.Cgroup = good
		resp, err := r.c.CreateMachine(r.ctx(), req)
		require.NoError(t, err, "create with cgroup %q", good)
		t.Cleanup(func() { r.remove(id) })
		assert.Equal(t, good, resp.GetMachine().GetCgroup(), "create reports the cgroup as given")
		assert.Equal(t, good, r.inspect(id).GetCgroup(), "inspect reports the cgroup as given")
		assert.Nil(t, r.inspect(id).GetEntrypointEnd(), "a Machine that never ran reports no entrypoint end")

		again := r.request(id)
		again.Cgroup = good + "x"
		_, err = r.c.CreateMachine(r.ctx(), again)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same request ID with another cgroup")
	}

	plain := r.name("rat-cgroup-none")
	assert.Empty(t, r.create(plain).GetCgroup(), "a Machine created with no cgroup reports none")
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

package runtimeapitest

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// createDisk creates an ext4 disk of the size and deletes it when the scenario ends, after the
// Machines the scenario creates later.
func (r *run) createDisk(id string, size uint64) *v1alpha2.Disk {
	r.t.Helper()
	return r.createDiskOf(id, size, v1alpha2.Filesystem_FILESYSTEM_EXT4)
}

// createDiskOf creates a disk of the size and filesystem and deletes it when the scenario ends.
func (r *run) createDiskOf(id string, size uint64, filesystem v1alpha2.Filesystem) *v1alpha2.Disk {
	r.t.Helper()
	resp, err := r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: id, RequestId: "req-" + id, SizeBytes: size, Filesystem: filesystem})
	require.NoError(r.t, err, "create disk %s", id)
	r.t.Cleanup(func() {
		if _, err := r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: id}); err != nil {
			r.t.Errorf("clean up: delete disk %s: %v", id, err)
		}
	})
	return resp.GetDisk()
}

func (r *run) disk(id string) *v1alpha2.Disk {
	r.t.Helper()
	resp, err := r.c.ListDisks(r.ctx(), &v1alpha2.ListDisksRequest{})
	require.NoError(r.t, err, "list disks")
	i := slices.IndexFunc(resp.GetDisks(), func(d *v1alpha2.Disk) bool { return d.GetId() == id })
	require.GreaterOrEqual(r.t, i, 0, "disk %s is listed", id)
	return resp.GetDisks()[i]
}

func (r *run) diskSnapshots() map[string]*v1alpha2.DiskSnapshot {
	r.t.Helper()
	resp, err := r.c.ListDiskSnapshots(r.ctx(), &v1alpha2.ListDiskSnapshotsRequest{})
	require.NoError(r.t, err, "list disk snapshots")
	require.True(r.t, slices.IsSortedFunc(resp.GetDiskSnapshots(), byID[*v1alpha2.DiskSnapshot]), "disk snapshots are ordered by identifier")
	out := map[string]*v1alpha2.DiskSnapshot{}
	for _, s := range resp.GetDiskSnapshots() {
		out[s.GetId()] = s
	}
	return out
}

func byID[T interface{ GetId() string }](a, b T) int {
	switch {
	case a.GetId() < b.GetId():
		return -1
	case a.GetId() > b.GetId():
		return 1
	}
	return 0
}

const mib = 1 << 20

// DiskSnapshots checks Snapshot disk, its repeat and its conflict, List disk snapshots, a disk
// created from a snapshot, which has the snapshot's filesystem and is a disk of its own after the
// snapshot is deleted, and Delete disk snapshot and its repeat.
func DiskSnapshots(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	source := r.name("conf-dsnap-src")
	r.createDisk(source, 64*mib)
	snap := r.name("conf-dsnap")
	req := &v1alpha2.SnapshotDiskRequest{DiskId: source, SnapshotId: snap, RequestId: "req-" + snap}
	t.Cleanup(func() { _, _ = r.c.DeleteDiskSnapshot(r.ctx(), &v1alpha2.DeleteDiskSnapshotRequest{SnapshotId: snap}) })
	for range 2 {
		resp, err := r.c.SnapshotDisk(r.ctx(), req)
		require.NoError(t, err, "snapshot disk, and again with the same request")
		got := resp.GetDiskSnapshot()
		assert.Equal(t, snap, got.GetId())
		assert.Equal(t, source, got.GetDiskId(), "a snapshot names the disk it was taken from")
		assert.Equal(t, uint64(64*mib), got.GetSizeBytes(), "a snapshot has the disk's size")
		assert.Equal(t, v1alpha2.Filesystem_FILESYSTEM_EXT4.String(), got.GetFilesystem().String(), "a snapshot has the disk's filesystem")
		assert.NotNil(t, got.GetCreatedAt(), "a snapshot reports when it was taken")
	}
	_, err := r.c.SnapshotDisk(r.ctx(), &v1alpha2.SnapshotDiskRequest{DiskId: source, SnapshotId: snap, RequestId: "req-other"})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "snapshot disk with a taken identifier under another request ID")
	_, err = r.c.SnapshotDisk(r.ctx(), &v1alpha2.SnapshotDiskRequest{DiskId: r.name("conf-absent"), SnapshotId: r.name("conf-dsnap"), RequestId: "req-absent"})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "snapshot a disk the node does not hold")
	require.Contains(t, r.diskSnapshots(), snap)

	_, err = r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: r.name("conf-small"), RequestId: "req-small", SizeBytes: 32 * mib, FromSnapshotId: snap})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create a disk from a snapshot below its size")
	copied := r.name("conf-dsnap-copy")
	resp, err := r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: copied, RequestId: "req-" + copied, SizeBytes: 64 * mib, FromSnapshotId: snap})
	require.NoError(t, err, "create a disk from a snapshot")
	t.Cleanup(func() { _, _ = r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: copied}) })
	assert.Equal(t, v1alpha2.Filesystem_FILESYSTEM_EXT4.String(), resp.GetDisk().GetFilesystem().String(), "a disk made from a snapshot has its filesystem")

	for range 2 {
		_, err := r.c.DeleteDiskSnapshot(r.ctx(), &v1alpha2.DeleteDiskSnapshotRequest{SnapshotId: snap})
		require.NoError(t, err, "delete the disk snapshot, and delete it again")
	}
	assert.NotContains(t, r.diskSnapshots(), snap)
	assert.Equal(t, uint64(64*mib), r.disk(copied).GetSizeBytes(), "a disk made from a deleted snapshot stays")
	r.disk(source)
	_, err = r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: r.name("conf-gone"), RequestId: "req-gone", SizeBytes: 64 * mib, FromSnapshotId: snap})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "create a disk from a deleted snapshot")
}

// DiskResize checks Resize disk: a smaller size is refused, a larger one grows the disk and its
// repeat changes nothing, a root disk is refused, and a disk a Running Machine holds grows only on
// a Driver with the disk resize capability.
func DiskResize(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	id := r.name("conf-resize")
	r.createDisk(id, 64*mib)
	_, err := r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: id, SizeBytes: 32 * mib})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "shrink a disk")
	for range 2 {
		_, err := r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: id, SizeBytes: 128 * mib})
		require.NoError(t, err, "grow a disk, and name the same size again")
		assert.Equal(t, uint64(128*mib), r.disk(id).GetSizeBytes(), "the disk is at the size named")
	}
	_, err = r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: r.name("conf-absent"), SizeBytes: 128 * mib})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "resize a disk the node does not hold")

	r.arm()
	machine := r.name("conf-resize-m")
	r.create(machine)
	_, err = r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: machine + "-root", SizeBytes: 1 << 30})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "resize a root disk")
	if !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		return // no disk but its root reaches a Machine without the hotplug capability
	}
	_, err = r.c.AttachDisk(r.ctx(), &v1alpha2.AttachDiskRequest{MachineId: machine, Disk: &v1alpha2.DiskAttachment{DiskId: id, MountPath: "/mnt/" + id}})
	require.NoError(t, err, "attach the disk")
	_, err = r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: id, SizeBytes: 160 * mib})
	require.NoError(t, err, "grow a disk a Created Machine holds")
	r.start(machine)
	_, err = r.c.ResizeDisk(r.ctx(), &v1alpha2.ResizeDiskRequest{DiskId: id, SizeBytes: 192 * mib})
	if r.capable(v1alpha2.Capability_CAPABILITY_DISK_RESIZE) {
		require.NoError(t, err, "grow a disk a Running Machine holds")
		assert.Equal(t, uint64(192*mib), r.disk(id).GetSizeBytes())
	} else {
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "grow a Running Machine's disk without the disk resize capability")
		assert.Equal(t, uint64(160*mib), r.disk(id).GetSizeBytes(), "a refused resize changes nothing")
	}
}

// Resources checks Set resources and the resource ceiling: a Machine created with no ceiling has
// one equal to its resources; a ceiling figure is set only where the Driver resizes that figure
// live, and elsewhere moves with the target; a target above the ceiling is refused; a Running
// Machine changes a figure live only with its capability, and its ceiling not at all; a Paused
// one refuses a change.
func Resources(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-res")
	created := r.create(id)
	assert.Equal(t, created.GetResources().GetCpuCount(), created.GetResourceCeiling().GetCpuCount(), "a Machine created with no ceiling has its resources as its ceiling")
	assert.Equal(t, created.GetResources().GetMemoryBytes(), created.GetResourceCeiling().GetMemoryBytes())
	cpu := created.GetResources().GetCpuCount()
	memory := created.GetResources().GetMemoryBytes()

	set := func(target, ceiling *v1alpha2.Resources) (*v1alpha2.SetResourcesResponse, error) {
		return r.c.SetResources(r.ctx(), &v1alpha2.SetResourcesRequest{MachineId: id, Target: target, ResourceCeiling: ceiling})
	}
	_, err := set(&v1alpha2.Resources{CpuCount: cpu, MemoryBytes: memory + 1}, nil)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a memory target that is not a multiple of 2 MiB")
	_, err = r.c.SetResources(r.ctx(), &v1alpha2.SetResourcesRequest{MachineId: r.name("conf-absent"), Target: created.GetResources()})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "set the resources of a Machine the node does not hold")

	cpuLive := r.capable(v1alpha2.Capability_CAPABILITY_CPU_RESIZE)
	memoryLive := r.capable(v1alpha2.Capability_CAPABILITY_MEMORY_RESIZE)
	target := &v1alpha2.Resources{CpuCount: cpu, MemoryBytes: memory + 64*mib}
	asked, want := &v1alpha2.Resources{}, &v1alpha2.Resources{CpuCount: cpu, MemoryBytes: target.GetMemoryBytes()}
	if cpuLive {
		asked.CpuCount, want.CpuCount = cpu+1, cpu+1
	}
	if memoryLive {
		asked.MemoryBytes, want.MemoryBytes = memory+128*mib, memory+128*mib
	}
	for range 2 {
		resp, err := set(target, asked)
		require.NoError(t, err, "set the resources of a Created Machine, and set them again")
		assert.Equal(t, target.GetMemoryBytes(), resp.GetResources().GetMemoryBytes())
		assert.Equal(t, want.GetCpuCount(), resp.GetResourceCeiling().GetCpuCount(), "the ceiling's CPU figure")
		assert.Equal(t, want.GetMemoryBytes(), resp.GetResourceCeiling().GetMemoryBytes(), "the ceiling's memory figure")
	}
	inspected := r.inspect(id)
	assert.Equal(t, target.GetMemoryBytes(), inspected.GetResources().GetMemoryBytes(), "inspect shows the resources held")
	assert.Equal(t, want.GetMemoryBytes(), inspected.GetResourceCeiling().GetMemoryBytes(), "inspect shows the ceiling")
	if memoryLive {
		_, err = set(&v1alpha2.Resources{CpuCount: cpu, MemoryBytes: want.GetMemoryBytes() + 2*mib}, nil)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a target above the ceiling")
	} else {
		_, err = set(target, &v1alpha2.Resources{MemoryBytes: target.GetMemoryBytes() + 64*mib})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "a memory ceiling above the resources without the memory resize capability")
	}

	r.start(id)
	grown := &v1alpha2.Resources{CpuCount: cpu, MemoryBytes: want.GetMemoryBytes()}
	_, err = set(grown, nil)
	if memoryLive {
		require.NoError(t, err, "grow a Running Machine's memory to its ceiling")
		assert.Equal(t, grown.GetMemoryBytes(), r.inspect(id).GetResources().GetMemoryBytes())
		_, err = set(grown, &v1alpha2.Resources{CpuCount: want.GetCpuCount(), MemoryBytes: grown.GetMemoryBytes() + 64*mib})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "change a Running Machine's ceiling")
	} else {
		_, err = set(&v1alpha2.Resources{CpuCount: cpu, MemoryBytes: memory}, nil)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "change a Running Machine's memory without the memory resize capability")
		assert.Equal(t, target.GetMemoryBytes(), r.inspect(id).GetResources().GetMemoryBytes(), "a refused change leaves the resources")
	}
	if !memoryLive {
		return // a Paused Machine's figure could change only live
	}
	_, err = r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: id})
	require.NoError(t, err, "pause")
	_, err = set(&v1alpha2.Resources{CpuCount: cpu, MemoryBytes: memory}, nil)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "change the resources of a Paused Machine")
	assert.Equal(t, grown.GetMemoryBytes(), r.inspect(id).GetResources().GetMemoryBytes(), "a refused change leaves the resources")
}

// RemoveImage checks Remove image: an empty digest is refused, a digest the node does not hold is
// already removed, and an image a Machine references stays listed.
func RemoveImage(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	_, err := r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "remove an empty digest")
	b := make([]byte, 32)
	_, err = rand.Read(b)
	require.NoError(t, err)
	_, err = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: "sha256:" + hex.EncodeToString(b)})
	require.NoError(t, err, "remove an image the node does not hold")

	r.create(r.name("conf-rmi"))
	_, err = r.c.RemoveImage(r.ctx(), &v1alpha2.RemoveImageRequest{Digest: cfg.ImageDigest})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "remove an image a Machine references")
	resp, err := r.c.ListImages(r.ctx(), &v1alpha2.ListImagesRequest{})
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(resp.GetImages(), func(im *v1alpha2.Image) bool { return im.GetDigest() == cfg.ImageDigest }), "a refused remove leaves the image listed")
}

// MachineFence checks a Machine's own fence: a Machine created fenced reports it, its fence is
// not armed at creation and refuses a start until a renewal naming the Machine arms it, and a
// renewal or inspection naming a Machine created without one, or none, is refused.
func MachineFence(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-fence")
	req := r.request(id)
	req.Fenced = true
	created, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create a fenced Machine")
	t.Cleanup(func() { r.remove(id) })
	assert.True(t, created.GetMachine().GetFenced(), "a Machine created fenced reports it")
	assert.True(t, r.inspect(id).GetFenced())

	inspect := func(machine string) (*v1alpha2.InspectDeadlineResponse, error) {
		return r.c.InspectDeadline(r.ctx(), &v1alpha2.InspectDeadlineRequest{MachineId: machine})
	}
	got, err := inspect(id)
	require.NoError(t, err, "inspect the Machine's fence")
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED.String(), got.GetStatus().GetPhase().String(), "the fence is not armed at creation")
	_, err = r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start a Machine whose fence is not armed")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_CREATED, "a refused start")

	renew := &v1alpha2.RenewDeadlineRequest{MachineId: id, Length: durationpb.New(armedFor), RenewalNumber: 1}
	_, err = r.c.RenewDeadline(r.ctx(), renew)
	require.NoError(t, err, "renew the Machine's fence")
	got, err = inspect(id)
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED.String(), got.GetStatus().GetPhase().String(), "a renewal naming the Machine arms its fence")
	r.start(id)

	plain := r.name("conf-unfenced")
	r.create(plain)
	_, err = inspect(plain)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "inspect the fence of a Machine created without one")
	renew.MachineId = plain
	_, err = r.c.RenewDeadline(r.ctx(), renew)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "renew the fence of a Machine created without one")
	_, err = inspect(r.name("conf-absent"))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "inspect the fence of a Machine the node does not hold")
}

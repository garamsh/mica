package runtimeapitest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Disks checks the disks a client creates (RA-48 to RA-50, RA-57, RA-58, RA-62): Create disk is
// idempotent by request ID and a conflict under anything else, the root disk's identifier among
// them; List disks reports every disk, root disks included, ordered, with its holder; a held disk
// is not deleted; Attach disk needs the hotplug capability in every state, and with it attaches a
// disk to a Created Machine, the repeat succeeding, and Detach disk gives it back. Delete disk of
// an absent disk succeeds.
func Disks(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	id := r.name("rat-disk")
	req := &v1alpha2.CreateDiskRequest{DiskId: id, RequestId: "req-" + id, SizeBytes: 1 << 20, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE}
	created, err := r.c.CreateDisk(r.ctx(), req)
	require.NoError(t, err, "create disk")
	t.Cleanup(func() {
		_, err := r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: id})
		if err != nil {
			t.Errorf("clean up: delete disk %s: %v", id, err)
		}
	})
	assert.Equal(t, id, created.GetDisk().GetId())
	assert.Equal(t, uint64(1<<20), created.GetDisk().GetSizeBytes())
	assert.Empty(t, created.GetDisk().GetHolderMachineId(), "a new disk is held by no Machine")

	_, err = r.c.CreateDisk(r.ctx(), req)
	require.NoError(t, err, "the same request again")
	other := &v1alpha2.CreateDiskRequest{DiskId: id, RequestId: req.GetRequestId(), SizeBytes: 2 << 20, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE}
	_, err = r.c.CreateDisk(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the disk's identifier with another size")

	machine := r.name("rat-disk-m")
	r.create(machine)
	root := machine + "-root"
	_, err = r.c.CreateDisk(r.ctx(), &v1alpha2.CreateDiskRequest{DiskId: root, RequestId: "req-" + root, SizeBytes: 1 << 20, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the identifier of a Machine's root disk")

	listed := func() map[string]*v1alpha2.Disk {
		t.Helper()
		resp, err := r.c.ListDisks(r.ctx(), &v1alpha2.ListDisksRequest{})
		require.NoError(t, err)
		assert.True(t, slices.IsSortedFunc(resp.GetDisks(), func(a, b *v1alpha2.Disk) int { return strings.Compare(a.GetId(), b.GetId()) }), "ordered by identifier")
		out := map[string]*v1alpha2.Disk{}
		for _, d := range resp.GetDisks() {
			out[d.GetId()] = d
		}
		return out
	}
	disks := listed()
	require.Contains(t, disks, id)
	require.Contains(t, disks, root, "List disks reports root disks")
	assert.Equal(t, machine, disks[root].GetHolderMachineId(), "a root disk is held by its Machine")
	_, err = r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: root})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "delete a disk a Machine holds")

	attach := &v1alpha2.AttachDiskRequest{MachineId: machine, Disk: &v1alpha2.DiskAttachment{DiskId: id}}
	if !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		_, err = r.c.AttachDisk(r.ctx(), attach)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "attach without the hotplug capability")
		assert.Empty(t, listed()[id].GetHolderMachineId(), "a refused attach changes nothing")
		assert.Empty(t, r.inspect(machine).GetDisks())
	} else {
		for range 2 {
			resp, err := r.c.AttachDisk(r.ctx(), attach)
			require.NoError(t, err, "attach, and attach again with the same parameters")
			require.Len(t, resp.GetMachine().GetDisks(), 1)
			assert.Equal(t, id, resp.GetMachine().GetDisks()[0].GetDiskId())
		}
		assert.Equal(t, machine, listed()[id].GetHolderMachineId(), "the Machine holds the attached disk")
		_, err = r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: id})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "delete an attached disk")

		second := r.name("rat-disk-m2")
		r.create(second)
		_, err = r.c.AttachDisk(r.ctx(), &v1alpha2.AttachDiskRequest{MachineId: second, Disk: &v1alpha2.DiskAttachment{DiskId: id}})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "attach a disk another Machine holds")

		for range 2 {
			resp, err := r.c.DetachDisk(r.ctx(), &v1alpha2.DetachDiskRequest{MachineId: machine, DiskId: id})
			require.NoError(t, err, "detach, and detach again")
			assert.Empty(t, resp.GetMachine().GetDisks())
		}
		assert.Empty(t, listed()[id].GetHolderMachineId(), "a detached disk has no holder")
	}

	for range 2 {
		_, err = r.c.DeleteDisk(r.ctx(), &v1alpha2.DeleteDiskRequest{DiskId: id})
		require.NoError(t, err, "delete disk, and delete it again")
	}
	assert.NotContains(t, listed(), id)
	r.remove(machine)
	assert.NotContains(t, listed(), root, "Delete Machine removes its root disk")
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

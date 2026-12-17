package runtimeapitest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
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

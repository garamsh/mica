package runtimeapitest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// Snapshots checks Snapshot (RA-32), Restore (RA-33), List snapshots (RA-141) and Delete snapshot
// (RA-142). Without the snapshot capability a snapshot is refused as unsupported. With it, a
// snapshot of a Created Machine is a failed precondition; one of a Running Machine leaves it
// Running, the repeat returns the same snapshot, List snapshots reports it with its source and
// image, a Restore makes a new Running Machine, its repeat returns it, and Delete snapshot removes
// the snapshot and succeeds again once it is absent.
func Snapshots(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	source := r.name("rat-snap-src")
	r.create(source)
	snap := r.name("rat-snap")
	req := &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: source}

	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		r.start(source)
		_, err := r.c.SnapshotMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "a snapshot without the capability")
		r.state(source, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a refused snapshot")
		return
	}

	_, err := r.c.SnapshotMachine(r.ctx(), req)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a snapshot of a Created Machine")
	r.start(source)
	taken, err := r.c.SnapshotMachine(r.ctx(), req)
	require.NoError(t, err, "a snapshot of a Running Machine")
	t.Cleanup(func() {
		_, err := r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap})
		if err != nil {
			t.Errorf("clean up: delete snapshot %s: %v", snap, err)
		}
	})
	assert.Equal(t, snap, taken.GetSnapshotId())
	assert.True(t, strings.HasPrefix(taken.GetDigest(), "sha256:"), "the snapshot's digest: %q", taken.GetDigest())
	r.state(source, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a snapshot")

	again, err := r.c.SnapshotMachine(r.ctx(), req)
	require.NoError(t, err, "the same snapshot request again")
	assert.Equal(t, taken.GetDigest(), again.GetDigest(), "the repeat returns the existing snapshot")

	list, err := r.c.ListSnapshots(r.ctx(), &v1alpha2.ListSnapshotsRequest{})
	require.NoError(t, err)
	assert.True(t, slices.IsSortedFunc(list.GetSnapshots(), func(a, b *v1alpha2.Snapshot) int { return strings.Compare(a.GetId(), b.GetId()) }), "ordered by identifier")
	i := slices.IndexFunc(list.GetSnapshots(), func(s *v1alpha2.Snapshot) bool { return s.GetId() == snap })
	require.GreaterOrEqual(t, i, 0, "List snapshots reports the snapshot")
	assert.Equal(t, source, list.GetSnapshots()[i].GetMachineId())
	driver := r.info().GetDrivers()[0]
	assert.Equal(t, driver.GetCpuModel(), list.GetSnapshots()[i].GetCpuModel(), "a snapshot taken on the node records the CPU model its Driver reports (RA-95)")
	assert.Equal(t, cfg.ImageDigest, list.GetSnapshots()[i].GetImageDigest())
	assert.NotNil(t, list.GetSnapshots()[i].GetCreatedAt(), "a snapshot reports when it was taken")

	restored := r.name("rat-snap-dst")
	restore := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap}
	resp, err := r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "restore")
	t.Cleanup(func() { r.remove(restored) })
	assert.Equal(t, restored, resp.GetMachine().GetId())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), resp.GetMachine().GetState().String(), "a restore is Running")
	assert.Equal(t, cfg.ImageDigest, resp.GetMachine().GetImageDigest())
	_, err = r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "the same restore again")
	other := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "other-" + restored, SnapshotId: snap}
	_, err = r.c.RestoreMachine(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the restored identifier under another request ID")

	r.remove(restored)
	r.remove(source)
	for range 2 {
		_, err = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap})
		require.NoError(t, err, "delete the snapshot, and delete it again")
	}
	list, err = r.c.ListSnapshots(r.ctx(), &v1alpha2.ListSnapshotsRequest{})
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(list.GetSnapshots(), func(s *v1alpha2.Snapshot) bool { return s.GetId() == snap }), "a deleted snapshot is not listed")
}

// Images checks List images (RA-127): the image of Config is listed, the images ordered by
// digest, each with its size.
func Images(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	resp, err := r.c.ListImages(r.ctx(), &v1alpha2.ListImagesRequest{})
	require.NoError(t, err)
	assert.True(t, slices.IsSortedFunc(resp.GetImages(), func(a, b *v1alpha2.Image) int { return strings.Compare(a.GetDigest(), b.GetDigest()) }), "ordered by digest")
	i := slices.IndexFunc(resp.GetImages(), func(im *v1alpha2.Image) bool { return im.GetDigest() == cfg.ImageDigest })
	require.GreaterOrEqual(t, i, 0, "the image the Machines run is listed")
	assert.NotZero(t, resp.GetImages()[i].GetSizeBytes(), "an image reports its size")
	assert.NotNil(t, resp.GetImages()[i].GetCreatedAt(), "an image reports when it was stored")
}

package runtimeapitest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Claims checks a claim volume of a Pod-form Machine (runtime-api.md, RA-198 to RA-200): a volume
// without its capacity or with a path that is not absolute is rejected; the Machine reports it; a
// second Machine is not started on the claim while the first runs; a snapshot is taken of the
// Paused Machine alone; and a restore takes the claim the snapshot recorded once, and is refused,
// naming the volume, when the claim was written since or is not the snapshot's.
func Claims(t *testing.T, cfg Config) {
	if !cfg.Pods || cfg.ClaimDirectory == "" {
		t.Skip("the node does not serve claim volumes (Config.ClaimDirectory)")
	}
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(16), "a claim volume is release 16")
	r.arm()
	claim := func() *v1alpha2.Volume {
		return &v1alpha2.Volume{Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM, HostPath: cfg.ClaimDirectory, SizeBytes: 64 << 20}
	}

	first := r.name("conf-claim")
	for name, mutate := range map[string]func(*v1alpha2.Volume){
		"a claim with no capacity":            func(v *v1alpha2.Volume) { v.SizeBytes = 0 },
		"a claim with no path":                func(v *v1alpha2.Volume) { v.HostPath = "" },
		"a claim with a path not absolute":    func(v *v1alpha2.Volume) { v.HostPath = "claims/data" },
		"a path on a volume that is a disk's": func(v *v1alpha2.Volume) { v.Medium = v1alpha2.VolumeMedium_VOLUME_MEDIUM_DISK },
	} {
		v := claim()
		mutate(v)
		_, err := r.c.CreateMachine(r.ctx(), r.podRequest(first, []*v1alpha2.Volume{v}))
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, name)
	}
	create := func(id string) *v1alpha2.Machine {
		resp, err := r.c.CreateMachine(r.ctx(), r.podRequest(id, []*v1alpha2.Volume{claim()}))
		require.NoError(t, err, "create %s with a claim", id)
		t.Cleanup(func() { r.remove(id) })
		return resp.GetMachine()
	}
	require.Len(t, create(first).GetPod().GetVolumes(), 1)
	r.start(first)
	r.state(first, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a start with a claim")
	held := r.inspect(first).GetPod().GetVolumes()[0]
	assert.Equal(t, cfg.ClaimDirectory, held.GetHostPath(), "the Machine reports where its claim is")
	assert.Equal(t, v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM.String(), held.GetMedium().String())

	second := r.name("conf-claim-second")
	create(second)
	_, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: second})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a start on a claim a Running Machine writes")

	stop := func(id string) {
		_, err := r.c.StopMachine(r.ctx(), &v1alpha2.StopMachineRequest{MachineId: id, GracePeriod: durationpb.New(time.Duration(0))})
		require.NoError(t, err, "stop %s", id)
	}
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		stop(first)
		r.start(second)
		return
	}
	snap := r.name("conf-claim-snap")
	take := &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: first}
	_, err = r.c.SnapshotMachine(r.ctx(), take)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a snapshot of a Running Machine with a claim")
	_, err = r.c.PauseMachine(r.ctx(), &v1alpha2.PauseMachineRequest{MachineId: first})
	require.NoError(t, err, "pause a Machine with a claim")
	_, err = r.c.SnapshotMachine(r.ctx(), take)
	require.NoError(t, err, "a snapshot of a Paused Machine with a claim")
	t.Cleanup(func() {
		if _, err := r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}); err != nil {
			t.Errorf("clean up: delete snapshot %s: %v", snap, err)
		}
	})
	stop(first)

	restore := func(id, volume string) error {
		_, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{
			MachineId: id, RequestId: "req-" + id, SnapshotId: snap,
			Claims: []*v1alpha2.ClaimPath{{Volume: volume, HostPath: cfg.ClaimDirectory}},
		})
		return err
	}
	stale := func(err error, volume, call string) {
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, call)
		named, ok := v1alpha2.StaleVolume(err)
		assert.True(t, ok, "%s: the Failure names the volume: %v", call, err)
		assert.Equal(t, volume, named, call)
	}
	stale(restore(r.name("conf-claim-other"), "other"), "other", "a restore with a claim the snapshot has not")
	restored := r.name("conf-claim-restored")
	require.NoError(t, restore(restored, "data"), "a restore on the claim as it was snapshotted")
	t.Cleanup(func() { r.remove(restored) })
	stop(restored)
	stale(restore(r.name("conf-claim-again"), "data"), "data", "a restore on a claim written since the snapshot")

	// The control: the claim itself is whole, and a boot takes it.
	r.start(second)
}

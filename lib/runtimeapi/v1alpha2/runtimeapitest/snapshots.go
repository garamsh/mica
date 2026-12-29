package runtimeapitest

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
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

// RestoredCommands checks that the commands a snapshot holds go on in a Machine restored from it,
// under the exec identifiers they were started by (RA-212): their output is read from its start, an
// input is written on after what they took, a signal ends one, and an identifier of no command is not
// found. The source Machine is gone by then. On a node without the snapshot capability it checks
// nothing.
func RestoredCommands(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return
	}
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(26), "a restored Machine answers for the snapshot's commands from release 26")
	r.arm()
	source := r.name("rat-cmd-src")
	r.create(source)
	r.start(source)
	copies, waits := r.name("rat-cmd-copy"), r.name("rat-cmd-wait")
	req := r.execRequest(source, copies, r.program("copy"))
	req.Stdin = true
	_, err := r.c.Exec(r.ctx(), req)
	require.NoError(t, err)
	_, err = r.c.Exec(r.ctx(), r.execRequest(source, waits, r.program("wait")))
	require.NoError(t, err)
	_, err = r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: source, ExecId: copies, Data: []byte("before ")})
	require.NoError(t, err)
	require.Equal(t, "before ", string(r.readExecUntil(source, copies, "before ")))

	snap := r.name("rat-cmd-snap")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: source})
	require.NoError(t, err, "a snapshot of a Running Machine")
	t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })
	r.remove(source)
	restored := r.name("rat-cmd-dst")
	_, err = r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap})
	require.NoError(t, err, "restore")
	t.Cleanup(func() { r.remove(restored) })

	taken, err := r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: restored, ExecId: copies})
	require.NoError(t, err, "ask what the command took")
	assert.EqualValues(t, len("before "), taken.GetAcceptedOffset())
	_, err = r.c.WriteExecInput(r.ctx(), &v1alpha2.WriteExecInputRequest{MachineId: restored, ExecId: copies, Offset: taken.GetAcceptedOffset(), Data: []byte("after"), Close: true})
	require.NoError(t, err, "write on")
	out, _, record := r.readExec(restored, copies)
	assert.Equal(t, "before after", string(out), "the output from its start")
	assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), record.GetStatus().String())
	assert.Equal(t, copies, record.GetExecId())

	_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: restored, ExecId: waits, Signal: 15})
	require.NoError(t, err, "SIGTERM")
	_, _, record = r.readExec(restored, waits)
	assert.Equal(t, int32(15), record.GetTermSignal(), "the command ended by the signal")

	_, err = r.readExecFrom(restored, r.name("unknown"), 0, 0)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a read of no command")
	_, err = r.c.SignalExec(r.ctx(), &v1alpha2.SignalExecRequest{MachineId: restored, ExecId: r.name("unknown"), Signal: 15})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a signal to no command")
}

// RestoreCgroup checks Restore's cgroup (RA-170). A restore naming text of neither form of
// Create Machine's cgroup is refused as invalid and makes no Machine. One naming a cgroup reports
// it as given in its answer, in Inspect and in List, and its repeat returns it; the same request ID
// with another cgroup is a conflict. A snapshot carries none: a restore naming none, of a snapshot
// whose Machine had one, reports none. The cgroups it names lie directly below the cgroup v2 root,
// the one parent every node has, since a restore starts its VMM there. On a node without the
// snapshot capability there is no snapshot to restore, and it checks nothing.
func RestoreCgroup(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return
	}
	r.arm()
	source := r.name("rat-rcg-src")
	create := r.request(source)
	create.Cgroup = "/" + source
	_, err := r.c.CreateMachine(r.ctx(), create)
	require.NoError(t, err, "create %s with a cgroup", source)
	t.Cleanup(func() { r.remove(source) })
	r.start(source)
	snap := r.name("rat-rcg-snap")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: source})
	require.NoError(t, err, "a snapshot of a Running Machine")
	t.Cleanup(func() {
		_, err := r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap})
		if err != nil {
			t.Errorf("clean up: delete snapshot %s: %v", snap, err)
		}
	})

	for _, bad := range []string{"relative/path", "/a/../b", "kubepods.slice", "a--b.slice:cri:c1", "a.slice:cri:"} {
		id := r.name("rat-rcg-bad")
		_, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: "req-" + id, SnapshotId: snap, Cgroup: bad})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "restore with cgroup "+strconv.Quote(bad))
		_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a refused restore makes no Machine")
	}

	restored := r.name("rat-rcg-dst")
	restore := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap, Cgroup: "/" + restored}
	resp, err := r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "restore with a cgroup")
	t.Cleanup(func() { r.remove(restored) })
	assert.Equal(t, restore.GetCgroup(), resp.GetMachine().GetCgroup(), "restore reports the cgroup as given")
	assert.Equal(t, restore.GetCgroup(), r.inspect(restored).GetCgroup(), "inspect reports the cgroup as given")
	list, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	i := slices.IndexFunc(list.GetMachines(), func(m *v1alpha2.Machine) bool { return m.GetId() == restored })
	require.GreaterOrEqual(t, i, 0, "List reports the restored Machine")
	assert.Equal(t, restore.GetCgroup(), list.GetMachines()[i].GetCgroup(), "List reports the cgroup as given")
	again, err := r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "the same restore again")
	assert.Equal(t, restore.GetCgroup(), again.GetMachine().GetCgroup())
	other := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: restore.GetRequestId(), SnapshotId: snap, Cgroup: restore.GetCgroup() + "x"}
	_, err = r.c.RestoreMachine(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same request ID with another cgroup")

	plain := r.name("rat-rcg-none")
	resp, err = r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: plain, RequestId: "req-" + plain, SnapshotId: snap})
	require.NoError(t, err, "restore with no cgroup")
	t.Cleanup(func() { r.remove(plain) })
	assert.Empty(t, resp.GetMachine().GetCgroup(), "a snapshot carries no cgroup")
	assert.Empty(t, r.inspect(plain).GetCgroup(), "a snapshot carries no cgroup")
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

// RestoreHostname checks Restore's hostname (RA-171). A restore naming one that is not a DNS label
// is refused as invalid and makes no Machine; one naming a label runs, and the same request ID with
// another hostname is a conflict. What the guest takes of it is the guest's, which a node without a
// guest cannot show. On a node without the snapshot capability it checks nothing.
func RestoreHostname(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return
	}
	r.arm()
	source := r.name("rat-rhn-src")
	_, err := r.c.CreateMachine(r.ctx(), r.request(source))
	require.NoError(t, err, "create %s", source)
	t.Cleanup(func() { r.remove(source) })
	r.start(source)
	snap := r.name("rat-rhn-snap")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: source})
	require.NoError(t, err, "a snapshot of a Running Machine")
	t.Cleanup(func() {
		if _, err := r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}); err != nil {
			t.Errorf("clean up: delete snapshot %s: %v", snap, err)
		}
	})

	for _, bad := range []string{"Upper", "-lead", "trail-", "dot.ted", strings.Repeat("a", 64)} {
		id := r.name("rat-rhn-bad")
		_, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: "req-" + id, SnapshotId: snap, Hostname: bad})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "restore with hostname "+strconv.Quote(bad))
		_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a refused restore makes no Machine")
	}

	restored := r.name("rat-rhn-dst")
	restore := &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap, Hostname: "ws-a"}
	_, err = r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "restore with a hostname")
	t.Cleanup(func() { r.remove(restored) })
	_, err = r.c.RestoreMachine(r.ctx(), restore)
	require.NoError(t, err, "the same request again")
	again := proto.CloneOf(restore)
	again.Hostname = "ws-b"
	_, err = r.c.RestoreMachine(r.ctx(), again)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same request ID with another hostname")
}

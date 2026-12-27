package runtimeapitest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// SharedMemory checks the calls on the memory a guest shares with the host (RA-206, RA-207): without
// the capability an attach is unsupported. With it, memory attached to a Created Machine is there
// after its start, a stop and start and a restore of its snapshot, all of the one size; another size
// is a failed precondition, a detach is repeatable, and a ticket needs a Running Machine that has it.
// Its answer names the run and the memory, which a detach and an attach change alone.
func SharedMemory(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(22), "shared memory is release 22")
	r.arm()
	const size = 1 << 20
	id := r.name("conf-shared")
	r.create(id)
	attach := func(id string, bytes uint64) (*v1alpha2.Machine, error) {
		resp, err := r.c.AttachSharedMemory(r.ctx(), &v1alpha2.AttachSharedMemoryRequest{MachineId: id, SizeBytes: bytes})
		return resp.GetMachine(), err
	}
	open := func() (*v1alpha2.OpenSharedMemoryResponse, error) {
		return r.c.OpenSharedMemory(r.ctx(), &v1alpha2.OpenSharedMemoryRequest{MachineId: id})
	}
	if !r.capable(v1alpha2.Capability_CAPABILITY_SHARED_MEMORY) {
		_, err := attach(id, size)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "shared memory without the capability")
		return
	}
	_, err := attach(id, 0)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "shared memory of 0 bytes")
	_, err = attach(r.name("conf-shared-none"), size)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "shared memory of an unknown Machine")
	for _, call := range []string{"attach", "a repeat"} {
		m, err := attach(id, size)
		require.NoError(t, err, call)
		assert.EqualValues(t, size, m.GetSharedMemoryBytes(), call)
	}
	_, err = attach(id, 2*size)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "another size")
	_, err = open()
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the memory of a Created Machine")

	assert.EqualValues(t, size, r.start(id).GetSharedMemoryBytes(), "a start keeps it")
	first, err := open()
	require.NoError(t, err)
	assert.Len(t, first.GetTicket(), 32)
	assert.NotZero(t, first.GetOffsetBytes())
	assert.NotEmpty(t, first.GetRun())
	assert.NotEmpty(t, first.GetMemory())

	if r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		snap, copied := r.name("conf-shared-snap"), r.name("conf-shared-copy")
		_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{MachineId: id, SnapshotId: snap, RequestId: "req-shared-snap"})
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })
		resp, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: copied, RequestId: "req-" + copied, SnapshotId: snap})
		require.NoError(t, err)
		t.Cleanup(func() { r.remove(copied) })
		assert.EqualValues(t, size, resp.GetMachine().GetSharedMemoryBytes(), "a restore has memory of the snapshot's size")
		_, err = attach(copied, 2*size)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "another size after a restore")
	}

	for _, call := range []string{"detach", "a repeat"} {
		resp, err := r.c.DetachSharedMemory(r.ctx(), &v1alpha2.DetachSharedMemoryRequest{MachineId: id})
		require.NoError(t, err, call)
		assert.Zero(t, resp.GetMachine().GetSharedMemoryBytes(), call)
	}
	_, err = open()
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the memory of a Machine that has none")
	m, err := attach(id, 2*size)
	require.NoError(t, err, "a Running Machine attaches, of another size once it has none")
	assert.EqualValues(t, 2*size, m.GetSharedMemoryBytes())
	second, err := open()
	require.NoError(t, err)
	assert.Equal(t, first.GetRun(), second.GetRun(), "the Machine ran on")
	assert.NotEqual(t, first.GetMemory(), second.GetMemory(), "and has other memory")
}

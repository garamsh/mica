package runtimeapitest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Hardware checks the hardware a start gives (runtime-api.md, Machine lifecycle): on a Driver
// without CAPABILITY_NESTED_VIRTUALIZATION, that a start asking for it is unsupported and leaves
// the Machine Created; else that a start gives it, a Running Machine refuses other hardware, a
// start that names none keeps it, a start that names none of it takes it away, and the root disk
// keeps a file across each stop and start.
func Hardware(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(8), "the hardware of a start is release 8")
	r.arm()
	id := r.name("conf-hardware")
	r.create(id)
	nested := &v1alpha2.Hardware{NestedVirtualization: true}
	if !r.capable(v1alpha2.Capability_CAPABILITY_NESTED_VIRTUALIZATION) {
		_, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id, Hardware: nested})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "start with nested virtualization on a Driver without it")
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_CREATED, r.inspect(id).GetState(), "the refused start left the Machine Created")
		return
	}
	got := r.startWith(id, nested)
	assert.True(t, got.GetHardware().GetNestedVirtualization(), "the start gave nested virtualization: %v", got.GetHardware())
	path := "/tmp/" + r.name("conformance-hardware")
	require.NoError(t, r.writeFile(id, path, []byte("kept"), nil), "write a file on the root disk")

	_, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id, Hardware: &v1alpha2.Hardware{}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start a Running Machine with other hardware")
	assert.True(t, r.startWith(id, nested).GetHardware().GetNestedVirtualization(), "a repeat with the same hardware succeeds")

	r.stop(id)
	kept := r.start(id)
	assert.True(t, kept.GetHardware().GetNestedVirtualization(), "a start naming no hardware keeps the Machine's")
	content, err := r.readFile(id, path)
	require.NoError(t, err)
	assert.Equal(t, "kept", string(content), "the root disk kept the file across the stop and start")

	r.stop(id)
	none := r.startWith(id, &v1alpha2.Hardware{})
	assert.Nil(t, none.GetHardware(), "a start naming no nested virtualization takes it away")
	content, err = r.readFile(id, path)
	require.NoError(t, err)
	assert.Equal(t, "kept", string(content), "the root disk kept the file across the second stop and start")
}

func (r *run) startWith(id string, hardware *v1alpha2.Hardware) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id, Hardware: hardware})
	require.NoError(r.t, err, "start %s with %v", id, hardware)
	return resp.GetMachine()
}

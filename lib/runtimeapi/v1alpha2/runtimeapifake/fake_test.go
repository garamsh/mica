package runtimeapifake_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapifake"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapitest"
)

const image = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The fake passes the conformance test with the snapshot and hotplug capabilities, and with none,
// where the scenarios check that the calls those capabilities gate are refused as unsupported.
func TestConformance(t *testing.T) {
	for name, options := range map[string][]runtimeapifake.Option{
		"default":         nil,
		"no capabilities": {runtimeapifake.WithCapabilities()},
	} {
		t.Run(name, func(t *testing.T) {
			fake := runtimeapifake.New(options...)
			fake.Provide(image, 64<<20)
			runtimeapitest.Run(t, runtimeapitest.Config{Conn: fake.Dial(t), ImageDigest: image})
		})
	}
}

// A capability set is reported as given.
func TestWithCapabilities_IsReported(t *testing.T) {
	fake := runtimeapifake.New(runtimeapifake.WithCapabilities(v1alpha2.Capability_CAPABILITY_CONSOLE))
	info, err := fake.GetRuntimeInfo(t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetDrivers(), 1)
	assert.Equal(t, []v1alpha2.Capability{v1alpha2.Capability_CAPABILITY_CONSOLE}, info.GetDrivers()[0].GetCapabilities())
}

// An entrypoint the test ends stops its Machine with the reason a node gives and the record, and a
// start clears the record.
func TestEndEntrypoint_StopsTheMachineWithItsRecord(t *testing.T) {
	fake := runtimeapifake.New()
	fake.Provide(image, 64<<20)
	ctx := t.Context()
	_, err := fake.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Minute), RenewalNumber: 1})
	require.NoError(t, err)
	_, err = fake.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: "m1", RequestId: "q1", ImageDigest: image, Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28})
	require.NoError(t, err)
	assert.False(t, fake.EndEntrypoint("m1", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED}), "a Created Machine runs no entrypoint")
	_, err = fake.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m1"})
	require.NoError(t, err)

	require.True(t, fake.EndEntrypoint("m1", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3}))
	m, err := fake.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED, m.GetMachine().GetState())
	assert.Equal(t, "the VMM ended with no call asking it to: the entrypoint exited with code 3", m.GetMachine().GetLastFailureReason())
	assert.Equal(t, int32(3), m.GetMachine().GetEntrypointEnd().GetExitCode())
	assert.Equal(t, "entrypoint", m.GetMachine().GetEntrypointEnd().GetExecId())

	_, err = fake.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	m, err = fake.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	assert.Nil(t, m.GetMachine().GetEntrypointEnd(), "a start clears the entrypoint's end")
}

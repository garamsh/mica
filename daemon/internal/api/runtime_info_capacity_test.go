package api_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/api"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/nodecapacity"
	capacitymemory "github.com/garamsh/mvmd/daemon/internal/nodecapacity/memory"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

func TestGetRuntimeInfo_ReportsEachFigureOfTheNodesCapacity(t *testing.T) {
	// Six different values, so a figure read into the wrong field fails.
	reader := capacitymemory.NewReader(nodecapacity.Capacity{
		CPUs: 6, MemoryBytes: 17 << 30, StateTotalBytes: 500 << 30, StateAvailableBytes: 123 << 30,
		MachineLimit: 250, Machines: 7,
	})
	srv := api.New(nil, emptyCatalog(), nil, nil, machine.DriverInfo{}, reader, nil)
	resp, err := srv.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	c := resp.GetCapacity()
	require.NotNil(t, c, "the capacity is reported")
	assert.EqualValues(t, 6, c.GetCpus())
	assert.EqualValues(t, 17<<30, c.GetMemoryBytes())
	assert.EqualValues(t, 500<<30, c.GetStateTotalBytes())
	assert.EqualValues(t, 123<<30, c.GetStateAvailableBytes())
	assert.EqualValues(t, 250, c.GetMachineLimit())
	assert.EqualValues(t, 7, c.GetMachines())
}

func TestGetRuntimeInfo_ReadsTheCapacityAtEachCall(t *testing.T) {
	reader := capacitymemory.NewReader(nodecapacity.Capacity{StateAvailableBytes: 100})
	srv := api.New(nil, emptyCatalog(), nil, nil, machine.DriverInfo{}, reader, nil)
	first, err := srv.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.EqualValues(t, 100, first.GetCapacity().GetStateAvailableBytes(), "the setup reported what it was given")

	reader.Set(nodecapacity.Capacity{StateAvailableBytes: 40})
	second, err := srv.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.EqualValues(t, 40, second.GetCapacity().GetStateAvailableBytes())
}

func TestGetRuntimeInfo_FailsRatherThanReportZeroWhenTheCapacityCannotBeRead(t *testing.T) {
	reader := capacitymemory.NewReader(nodecapacity.Capacity{CPUs: 2})
	srv := api.New(nil, emptyCatalog(), nil, nil, machine.DriverInfo{}, reader, nil)
	_, err := srv.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err, "control: the same server answers while the capacity reads")

	reader.Fail(errors.New("statfs failed"))
	resp, err := srv.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, v1alpha2.KindOf(err))
}

func TestGetRuntimeInfo_ReportsTheMachinePrefixesInCIDRFormOneForEachFamily(t *testing.T) {
	reader := capacitymemory.NewReader(nodecapacity.Capacity{})
	prefixes := []netip.Prefix{netip.MustParsePrefix("10.77.0.5/24"), netip.MustParsePrefix("fd77::/64")}
	resp, err := api.New(nil, emptyCatalog(), nil, nil, machine.DriverInfo{}, reader, nil, api.WithMachinePrefixes(prefixes...)).GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.77.0.0/24", "fd77::/64"}, resp.GetMachinePrefixes(), "each with its host bits clear")

	none, err := api.New(nil, emptyCatalog(), nil, nil, machine.DriverInfo{}, reader, nil).GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.Empty(t, none.GetMachinePrefixes(), "a node with no network section reports none")
}

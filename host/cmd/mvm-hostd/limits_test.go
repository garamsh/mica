package main

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/api"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
)

func TestMachineLimits_TheDefaultsAre20MbitsAnd256Connections(t *testing.T) {
	def, most, err := machineLimits{defaultBandwidthMbps, defaultBandwidthMbps, defaultConnections, defaultConnections}.check()
	require.NoError(t, err)
	assert.Equal(t, network.Limits{BandwidthMbps: 20, Connections: 256}, def)
	assert.Equal(t, def, most)
}

func TestMachineLimits_RefusesAZeroALimitPastTheBoundAndADefaultAboveItsMost(t *testing.T) {
	for what, l := range map[string]machineLimits{
		"a zero rate":                        {0, 20, 256, 256},
		"a zero most of connections":         {20, 20, 256, 0},
		"a rate past the bound":              {20, network.MaxBandwidthMbps + 1, 256, 256},
		"connections past the bound":         {20, 20, 256, network.MaxConnections + 1},
		"a default rate above its most":      {40, 20, 256, 256},
		"default connections above the most": {20, 20, 512, 256},
	} {
		_, _, err := l.check()
		assert.Error(t, err, what)
	}
	_, _, err := machineLimits{20, network.MaxBandwidthMbps, 256, network.MaxConnections}.check()
	assert.NoError(t, err, "control: a most at the bound")
}

// listed is a runtime whose ListMachines answers the machines it holds.
type listed struct {
	infoRuntime
	ms []mvmd.Machine
}

func (l listed) ListMachines(context.Context) ([]mvmd.Machine, error) { return l.ms, nil }

func TestMachineAddresses_CarryTheLimitsEachMicroVMWasCreatedWith(t *testing.T) {
	rt := listed{ms: []mvmd.Machine{
		{ID: "limited", Addresses: []string{"10.0.0.9"}, Annotations: map[string]string{api.LimitsAnnotation: `{"connections":64}`}},
		{ID: "plain", Addresses: []string{"10.0.0.10"}},
		{ID: "garbled", Addresses: []string{"10.0.0.11"}, Annotations: map[string]string{api.LimitsAnnotation: `{"connections":`}},
	}}
	got, err := machineAddresses(rt)(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []network.Machine{
		{Address: netip.MustParseAddr("10.0.0.9"), Limits: network.Limits{Connections: 64}},
		{Address: netip.MustParseAddr("10.0.0.10")},
		{Address: netip.MustParseAddr("10.0.0.11")},
	}, got, "one with none, or one whose annotation does not parse, asks for none")
}

package main

import (
	"fmt"

	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// The host's egress limits when no flag sets them (ADR 0105): 20 Mbit/s and 256 connections at once
// for a Machine whose create asks for none, and as the most a create may ask for.
const (
	defaultBandwidthMbps = 20
	defaultConnections   = 256
)

// machineLimits are the flags of a host's egress limits.
type machineLimits struct {
	bandwidth, bandwidthMax, connections, connectionsMax uint
}

// check refuses a limit that is zero or past what the firewall's rule takes, and a default above its
// most, which no create could then be held to.
func (l machineLimits) check() (def, most network.Limits, err error) {
	for _, f := range []struct {
		name string
		v    uint
	}{{"--machine-bandwidth", l.bandwidth}, {"--machine-bandwidth-max", l.bandwidthMax}, {"--machine-connections", l.connections}, {"--machine-connections-max", l.connectionsMax}} {
		if f.v == 0 || f.v > maxLimit {
			return network.Limits{}, network.Limits{}, fmt.Errorf("%s is %d, and is to be 1 to %d", f.name, f.v, maxLimit)
		}
	}
	if l.bandwidth > l.bandwidthMax {
		return network.Limits{}, network.Limits{}, fmt.Errorf("--machine-bandwidth %d is above --machine-bandwidth-max %d", l.bandwidth, l.bandwidthMax)
	}
	if l.connections > l.connectionsMax {
		return network.Limits{}, network.Limits{}, fmt.Errorf("--machine-connections %d is above --machine-connections-max %d", l.connections, l.connectionsMax)
	}
	def = network.Limits{BandwidthMbps: uint32(l.bandwidth), Connections: uint32(l.connections)}
	most = network.Limits{BandwidthMbps: uint32(l.bandwidthMax), Connections: uint32(l.connectionsMax)}
	return def, most, nil
}

// maxLimit bounds each flag, so its rate in bytes per second, and its count, fit nft's numbers.
const maxLimit = 1_000_000

// report is the host's limits as GET /v1/host reports them.
func report(def, most network.Limits) *hostapi.MachineLimits {
	return &hostapi.MachineLimits{
		Default: hostapi.EgressLimits{BandwidthMbps: def.BandwidthMbps, Connections: def.Connections},
		Max:     hostapi.EgressLimits{BandwidthMbps: most.BandwidthMbps, Connections: most.Connections},
	}
}

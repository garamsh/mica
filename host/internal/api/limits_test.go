package api

import (
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/hostapi"
)

func TestMicroVM_AMachineIsHeldToTheEgressLimitsItsCreateAsksFor(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	body := createBody()
	body["egressLimits"] = map[string]any{"bandwidthMbps": 5, "connections": 64}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, string(b))
	rules := e.nft.ruleset()
	assert.Contains(t, rules, `ip saddr { 10.1.0.5 } ct state new add @conns_64 { ip saddr ct count over 64 }`, "held to its connections")
	assert.Contains(t, rules, `ip saddr { 10.1.0.5 } update @rate_5 { ip saddr limit rate over 625000 bytes/second`, "held to its rate")
	assert.Equal(t, `{"bandwidthMbps":5,"connections":64}`, e.rt.machines["web"].Annotations[LimitsAnnotation], "mvmd keeps them with the microVM")

	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 200, code, "a repeat with the same limits: %s", b)
	body["egressLimits"] = map[string]any{"bandwidthMbps": 10}
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 409, code, "a repeat with other limits would change a live Machine's: %s", b)
}

func TestMicroVM_AMachineThatAsksForNoLimitsIsHeldToTheHosts(t *testing.T) {
	e := start(t)
	e.nets.Base.Limits = network.Limits{BandwidthMbps: 20, Connections: 256}
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
	require.Equal(t, 201, code, string(b))
	assert.NotContains(t, e.rt.machines["web"].Annotations, LimitsAnnotation, "a create that asks for none sets no annotation")
	rules := e.nft.ruleset()
	assert.Contains(t, rules, `ip saddr { 10.1.0.5 } ct state new add @conns_256`)
	assert.Contains(t, rules, `ip saddr { 10.1.0.5 } update @rate_20 `)
}

func TestMicroVM_EgressLimitsOnANetworkAreRefused(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, _ := e.do(t, c, "PUT", "/v1/networks/a", hostapi.NetworkRequest{Prefix: "10.1.0.0/16"})
	require.Equal(t, 200, code)
	body := createBody()
	body["network"] = "a"
	body["egressLimits"] = map[string]any{"connections": 64}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 422, code, string(b))
	var eb hostapi.ErrorBody
	require.NoError(t, json.Unmarshal(b, &eb))
	assert.Equal(t, []string{"egressLimits"}, eb.Fields)
	assert.NotContains(t, e.rt.machines, "web", "nothing is made")

	delete(body, "egressLimits")
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 201, code, "control: the same create without limits: %s", b)
}

var hostLimits = hostapi.MachineLimits{
	Default: hostapi.EgressLimits{BandwidthMbps: 20, Connections: 256},
	Max:     hostapi.EgressLimits{BandwidthMbps: 40, Connections: 512},
}

func TestHost_ReportsTheMachinesEgressLimits(t *testing.T) {
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.MachineLimits = &hostLimits })
	code, b := e.do(t, e.as(t, ReaderOrganization), "GET", "/v1/host", nil)
	require.Equal(t, 200, code)
	var h hostapi.Host
	require.NoError(t, json.Unmarshal(b, &h))
	assert.Equal(t, &hostLimits, h.MachineLimits)

	other := start(t)
	code, b = other.do(t, other.as(t, ReaderOrganization), "GET", "/v1/host", nil)
	require.Equal(t, 200, code)
	h = hostapi.Host{}
	require.NoError(t, json.Unmarshal(b, &h))
	assert.Nil(t, h.MachineLimits, "control: a host given none reports none")
}

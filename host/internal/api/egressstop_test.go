package api

import (
	"encoding/json"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/hostapi"
)

func TestMicroVM_AMachineKeepsTheOwnerItsCreateNames(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	body := createBody()
	body["owner"] = map[string]any{"caller": "org-1", "machine": "bot"}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, string(b))
	assert.Equal(t, egresslimit.Owner{Caller: "org-1", Machine: "bot"}, MachineOwner(e.rt.machines["web"]), "mvmd keeps the owner with the microVM")
	body["owner"] = map[string]any{"caller": "org-2", "machine": "bot"}
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 409, code, "a repeat with another owner: %s", b)

	code, _ = e.do(t, c, "PUT", "/v1/networks/a", hostapi.NetworkRequest{Prefix: "10.1.0.0/16"})
	require.Equal(t, 200, code)
	onNet := createBody()
	onNet["name"], onNet["network"] = "member", "a"
	onNet["owner"] = map[string]any{"caller": "org-1"}
	code, b = e.do(t, c, "POST", "/v1/microvms", onNet)
	require.Equal(t, 422, code, string(b))
	var eb hostapi.ErrorBody
	require.NoError(t, json.Unmarshal(b, &eb))
	assert.Equal(t, []string{"owner"}, eb.Fields, "a network's member is not a Machine and has no owner")
	delete(onNet, "owner")
	code, b = e.do(t, c, "POST", "/v1/microvms", onNet)
	assert.Equal(t, 201, code, "control: the same create without an owner: %s", b)
}

func TestMicroVM_ReportsTheHostsStopWhileTheMicroVMDoesNotRun(t *testing.T) {
	stops, err := egresslimit.OpenStops(filepath.Join(t.TempDir(), "stops.json"))
	require.NoError(t, err)
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.EgressStops = stops })
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
	require.Equal(t, 201, code, string(b))
	at := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	require.NoError(t, stops.Put("web", egresslimit.Stop{Reason: egresslimit.ReasonEgressLimit, Detail: "why", At: at}))

	read := func() hostapi.MicroVM {
		code, b := e.do(t, c, "GET", "/v1/microvms/web", nil)
		require.Equal(t, 200, code, string(b))
		var v hostapi.MicroVM
		require.NoError(t, json.Unmarshal(b, &v))
		return v
	}
	assert.Nil(t, read().HostStop, "a running microVM reports no stop")

	m := e.rt.machines["web"]
	m.State = mvmd.StateStopped
	e.rt.machines["web"] = m
	assert.Equal(t, &hostapi.HostStop{Reason: hostapi.StopEgressLimit, Detail: "why", At: at}, read().HostStop, "a microVM the host stopped says why")

	code, b = e.do(t, c, "POST", "/v1/microvms/web/start", nil)
	require.Equal(t, 200, code, string(b))
	_, kept := stops.Get("web")
	assert.False(t, kept, "a start ends the stop")
	m = e.rt.machines["web"]
	m.State = mvmd.StateStopped
	e.rt.machines["web"] = m
	assert.Nil(t, read().HostStop, "a later stop not the host's reports none")

	require.NoError(t, stops.Put("web", egresslimit.Stop{Reason: egresslimit.ReasonEgressLimit, Detail: "why", At: at}))
	code, b = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 204, code, string(b))
	_, kept = stops.Get("web")
	assert.False(t, kept, "a delete ends the stop")
}

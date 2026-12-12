package api

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/hostapi"
)

func hostDirBody() map[string]any {
	b := createBody()
	b["hostDirectory"] = map[string]any{"path": "/srv/share/bot", "mountPath": "/workspace"}
	return b
}

func startSingleHost(t *testing.T, mvmdAllows bool) *env {
	t.Helper()
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.SingleHost = true })
	e.rt.info.HostDirectory = mvmdAllows
	return e
}

func TestMicroVM_ASingleHostWhoseMvmdAllowsADirectoryGivesItToTheMicroVM(t *testing.T) {
	e := startSingleHost(t, true)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", hostDirBody())
	require.Equal(t, 201, code, string(b))
	var v hostapi.MicroVM
	require.NoError(t, json.Unmarshal(b, &v))
	assert.Equal(t, &hostapi.HostDirectory{Path: "/srv/share/bot", MountPath: "/workspace"}, v.HostDirectory)

	code, b = e.do(t, c, "POST", "/v1/microvms", hostDirBody())
	assert.Equal(t, 200, code, "a repeat with the same directory: %s", b)
	other := hostDirBody()
	other["hostDirectory"] = map[string]any{"path": "/srv/share/bot", "mountPath": "/other"}
	code, b = e.do(t, c, "POST", "/v1/microvms", other)
	assert.Equal(t, 409, code, "a repeat with another mount path would change a live microVM: %s", b)
}

func TestMicroVM_AHostDirectoryIsRefusedWhereTheHostCannotGiveOne(t *testing.T) {
	for name, e := range map[string]*env{
		"not single-host":  func() *env { e := start(t); e.rt.info.HostDirectory = true; return e }(),
		"mvmd allows none": startSingleHost(t, false),
	} {
		t.Run(name, func(t *testing.T) {
			code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", hostDirBody())
			require.Equal(t, 422, code, string(b))
			assert.Equal(t, []string{"hostDirectory"}, errorBody(t, b).Fields)
			assert.NotContains(t, e.rt.machines, "web", "nothing is made")
		})
	}
}

// A node that allowed a directory when Info said so and refuses it at the create
// gets the same 422 as one that said it did not, and the microVM is not made.
func TestMicroVM_AHostDirectoryMvmdRefusesAtTheCreateIs422(t *testing.T) {
	e := startSingleHost(t, true)
	e.rt.failAt = map[string]error{"createMachine web": fmt.Errorf("%w: the node allows no host directory", mvmd.ErrPrecondition)}
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", hostDirBody())
	require.Equal(t, 422, code, string(b))
	assert.Equal(t, []string{"hostDirectory"}, errorBody(t, b).Fields)
	assert.NotContains(t, e.rt.machines, "web")
}

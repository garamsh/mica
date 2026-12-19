package machine_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

const (
	usrLayer = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	badLayer = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	usrUUID  = "0b8f6a4e-3c1d-4f2a-9e7b-5d6c8a1f2e3d"
)

// layerDir is a layer directory that holds usrLayer and a badLayer that fails its checks.
type layerDir struct{}

func (layerDir) Open(_ context.Context, digest string) (machine.LayerFile, error) {
	switch digest {
	case usrLayer:
		return machine.LayerFile{Layer: machine.Layer{Digest: usrLayer, SizeBytes: 4096, UUID: usrUUID}, Path: "/layers/a"}, nil
	case badLayer:
		return machine.LayerFile{}, fmt.Errorf("%w: it hashes to another digest", machine.ErrLayerInvalid)
	}
	return machine.LayerFile{}, machine.ErrLayerAbsent
}

func layerEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
	e.guest.Layer(machine.DiskID("layer/"+usrLayer), usrUUID)
	e.inState(t, "m", machine.StateRunning)
	require.NoError(t, e.svc.AttachLayer(context.Background(), "m", usrLayer))
	return e
}

func plugin(base string) []machine.Plugin {
	return []machine.Plugin{{Name: "p", UsrLayer: usrLayer, Base: machine.PluginBase{OSID: base}, Services: []machine.PluginService{{Name: "s", Argv: []string{"wait"}}}}}
}

// A node with no layer directory refuses every layer call, naming the setting.
func TestLayers_ANodeWithNoLayerDirectoryRefusesThem(t *testing.T) {
	ctx := context.Background()
	e := newEnv(hotplugAndResize...)
	e.inState(t, "m", machine.StateRunning)
	requireKind(t, e.svc.AttachLayer(ctx, "m", usrLayer), machine.ErrPreconditionFailed)
	requireKind(t, e.svc.DetachLayer(ctx, "m", usrLayer), machine.ErrPreconditionFailed)
	_, err := e.svc.ApplyPlugins(ctx, "m", plugin(""))
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, "layers.directory")
}

// A layer file that fails its checks is refused as precondition failed, and the Machine records
// nothing; one the directory holds no file of is not found.
func TestAttachLayer_AFileThatFailsItsChecksIsRefused(t *testing.T) {
	ctx := context.Background()
	e := layerEnv(t)
	requireKind(t, e.svc.AttachLayer(ctx, "m", badLayer), machine.ErrPreconditionFailed)
	requireKind(t, e.svc.AttachLayer(ctx, "m", "sha256:"+fmt.Sprintf("%064d", 0)), machine.ErrNotFound)
	m, err := e.svc.Inspect(ctx, "m")
	require.NoError(t, err)
	assert.Equal(t, []machine.Layer{{Digest: usrLayer, SizeBytes: 4096, UUID: usrUUID}}, m.Layers, "only the layer that passed is attached")
}

// An agent that did not name plugins/v1 at its boot is not asked to apply plugins; the next boot
// whose agent names it is.
func TestApplyPlugins_RefusedOnAnAgentWithoutTheFeature(t *testing.T) {
	ctx := context.Background()
	e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
	e.guest.Layer(machine.DiskID("layer/"+usrLayer), usrUUID)
	e.guest.SetAgent(machine.GuestAgent{Version: "0.0.1", Features: []string{machine.FeatureTerminal}})
	e.inState(t, "m", machine.StateRunning)
	require.NoError(t, e.svc.AttachLayer(ctx, "m", usrLayer))

	_, err := e.svc.ApplyPlugins(ctx, "m", plugin(""))
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, machine.FeaturePlugins)
	assert.Zero(t, e.guest.Calls("apply-plugins"))

	// Control: the agent of the next boot names it, and the same call applies.
	require.NoError(t, e.svc.Stop(ctx, "m", 0))
	e.guest.SetAgent(machine.GuestAgent{Version: "memory", Features: []string{machine.FeaturePlugins}})
	require.NoError(t, e.svc.Start(ctx, "m"))
	execs, err := e.svc.ApplyPlugins(ctx, "m", plugin(""))
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, []machine.GuestPlugin{{Name: "p", UsrUUID: usrUUID, Services: []machine.PluginService{{Name: "s", Argv: []string{"wait"}}}}}, e.guest.Plugins("m"), "the guest takes the layer by its filesystem UUID")
}

// A plugin the guest refuses for its base is precondition failed naming the plugin and the
// guest's reason, and the guest merged nothing.
func TestApplyPlugins_APluginTheGuestRefusesIsPreconditionFailed(t *testing.T) {
	e := layerEnv(t)
	_, err := e.svc.ApplyPlugins(context.Background(), "m", plugin("debian"))
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, `plugin "p"`)
	assert.Empty(t, e.guest.Plugins("m"))
}

// A Machine that holds a layer is not snapshotted until a snapshot records layers.
func TestSnapshot_RefusedForAMachineThatHoldsALayer(t *testing.T) {
	e := newEnvWith(append(hotplugAndResize, machine.CapabilitySnapshot), machine.WithLayers(layerDir{}))
	e.guest.Layer(machine.DiskID("layer/"+usrLayer), usrUUID)
	e.inState(t, "m", machine.StateRunning)
	require.NoError(t, e.svc.AttachLayer(context.Background(), "m", usrLayer))
	err := e.svc.Snapshot(context.Background(), "m", "snap", "req")
	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, usrLayer)
}

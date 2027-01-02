package runtimeapitest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// absentLayer is a digest no node's layer directory holds.
const absentLayer = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// Layers checks the layer calls and Apply plugins (runtime-api.md, Plugin layers): with
// Config.Layers empty, that a node with no layer directory refuses them; else that a file that
// does not hash to its digest is refused, that two Machines attach one layer, that a Machine keeps its layers across a stop and start, that Apply plugins
// starts each service and refuses a layer not attached, that a merged layer does not detach,
// and that a snapshot of a Machine with layers records them, in their slots, for its restore.
func Layers(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(9), "the layer calls are release 7, a snapshot's layers release 9")
	r.arm()
	id := r.name("conf-layers")
	r.create(id)
	if len(cfg.Layers) == 0 {
		_, err := r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: absentLayer})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "attach a layer on a node with no layer directory")
		return
	}
	require.Len(t, cfg.Layers, 2, "Config.Layers names two layers on a node with a layer directory")
	require.NotEmpty(t, cfg.CorruptLayer, "Config.CorruptLayer names a corrupt layer on a node with a layer directory")
	usr, etc := cfg.Layers[0], cfg.Layers[1]

	_, err := r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: "latest"})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "attach a layer named by no digest")
	if !r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		_, err = r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: usr.GetDigest()})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "attach a layer on a Driver without hotplug")
		return
	}
	_, err = r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: absentLayer})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "attach a layer the node does not hold")
	_, err = r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: cfg.CorruptLayer})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "attach a layer whose file does not hash to its digest")
	assert.Empty(t, r.inspect(id).GetLayers(), "a refused attach records no layer")
	_, err = r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: r.name("conf-absent"), Digest: usr.GetDigest()})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "attach a layer to no Machine")

	got := r.attachLayer(id, usr.GetDigest())
	require.Len(t, got.GetLayers(), 1)
	assert.True(t, proto.Equal(usr, got.GetLayers()[0]), "the Machine reports the layer's digest, size and filesystem UUID: %v", got.GetLayers()[0])
	again := r.attachLayer(id, usr.GetDigest())
	assert.Len(t, again.GetLayers(), 1, "a repeat attaches nothing more")

	other := r.name("conf-layers-other")
	r.create(other)
	assert.Len(t, r.attachLayer(other, usr.GetDigest()).GetLayers(), 1, "a second Machine attaches the layer the first holds")

	running := r.start(id)
	assert.Len(t, running.GetLayers(), 1, "a start keeps the layer attached while Created")
	both := r.attachLayer(id, etc.GetDigest())
	require.Len(t, both.GetLayers(), 2, "a Running Machine attaches a layer")
	assert.True(t, proto.Equal(etc, both.GetLayers()[1]), "the hot-plugged layer is reported: %v", both.GetLayers()[1])

	if r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		snap := r.name("conf-layers-snap")
		_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{MachineId: id, SnapshotId: snap, RequestId: "req-layers-snap"})
		require.NoError(t, err, "snapshot a Machine that holds layers (release 9)")
		t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })
		restored := r.name("conf-layers-restored")
		resp, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap})
		require.NoError(t, err, "restore a snapshot that recorded layers")
		t.Cleanup(func() { r.remove(restored) })
		require.Len(t, resp.GetMachine().GetLayers(), 2, "the restored Machine has the snapshot's layers")
		for i, want := range []*v1alpha2.Layer{usr, etc} {
			assert.True(t, proto.Equal(want, resp.GetMachine().GetLayers()[i]), "layer %d in the slot it held: %v", i, resp.GetMachine().GetLayers()[i])
		}
		r.remove(restored)
	}

	plugin := &v1alpha2.Plugin{
		Name: "conformance", UsrLayer: usr.GetDigest(), EtcLayer: etc.GetDigest(),
		Services: []*v1alpha2.PluginService{{Name: "waiter", Argv: r.program("wait"), Restart: v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS}},
	}
	_, err = r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: id, Plugins: []*v1alpha2.Plugin{{Name: "stray", UsrLayer: absentLayer}}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "apply a plugin whose layer the Machine has not attached")
	_, err = r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: other, Plugins: []*v1alpha2.Plugin{plugin}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "apply plugins on a Created Machine")

	applied, err := r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: id, Plugins: []*v1alpha2.Plugin{plugin}})
	require.NoError(t, err, "apply a plugin of the two attached layers")
	require.Len(t, applied.GetServices(), 1, "the response names the plugin's one service")
	svc := applied.GetServices()[0]
	assert.Equal(t, "conformance", svc.GetPlugin())
	assert.Equal(t, "waiter", svc.GetService())
	assert.Zero(t, svc.GetRestarts(), "a service that was started once was not started again")
	assert.Nil(t, svc.GetLastEnd(), "and no run before it ended")
	_, _, record, err := r.readExecOnce(id, svc.GetExecId(), 0, 0)
	require.NoError(t, err, "the service's exec is read as an exec is")
	assert.Nil(t, record, "the service runs")

	_, err = r.c.DetachLayer(r.ctx(), &v1alpha2.DetachLayerRequest{MachineId: id, Digest: usr.GetDigest()})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "detach a layer a merged plugin holds")

	none, err := r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: id})
	require.NoError(t, err, "apply no plugins, which unmerges the one")
	assert.Empty(t, none.GetServices())
	_, _, record = r.readExec(id, svc.GetExecId())
	assert.NotEqual(t, v1alpha2.ExecStatus_EXEC_STATUS_STARTED.String(), record.GetStatus().String(), "the unmerged plugin's service ends")

	left, err := r.c.DetachLayer(r.ctx(), &v1alpha2.DetachLayerRequest{MachineId: id, Digest: usr.GetDigest()})
	require.NoError(t, err, "detach a layer no plugin holds")
	require.Len(t, left.GetMachine().GetLayers(), 1)
	assert.Equal(t, etc.GetDigest(), left.GetMachine().GetLayers()[0].GetDigest())
	repeat, err := r.c.DetachLayer(r.ctx(), &v1alpha2.DetachLayerRequest{MachineId: id, Digest: usr.GetDigest()})
	require.NoError(t, err, "a repeat detach finds nothing and succeeds")
	assert.Len(t, repeat.GetMachine().GetLayers(), 1)

	r.stop(id)
	assert.Len(t, r.start(id).GetLayers(), 1, "a Machine keeps its layers across a stop and start")
	assert.Len(t, r.inspect(other).GetLayers(), 1, "the other Machine still holds the shared layer")
}

func (r *run) attachLayer(id, digest string) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.AttachLayer(r.ctx(), &v1alpha2.AttachLayerRequest{MachineId: id, Digest: digest})
	require.NoError(r.t, err, "attach the layer %s to %s", digest, id)
	return resp.GetMachine()
}

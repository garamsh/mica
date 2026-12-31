package node

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// unmarkable refuses to write the mark of an engine.
type unmarkable struct{ *fakeSandboxes }

func (u unmarkable) SetAnnotation(ctx context.Context, ref nodeapi.Sandbox, rv, key string, value *string) (string, error) {
	if key == workspaceapi.AnnotationEngineInside {
		return "", assert.AnError
	}
	return u.fakeSandboxes.SetAnnotation(ctx, ref, rv, key, value)
}

// A plugin that is an engine is merged only once its Sandbox has the mark, which stays when the plugin is
// turned off. A plugin that is none, the control, leaves no mark.
func TestPlugins_MarksASandboxBeforeAnEngineIsMergedAndNeverUnmarksIt(t *testing.T) {
	f := newPlugins(t, nil, nil)
	base := plugin.Base{OSID: "ubuntu", OSVersionID: "24.04", Architecture: "amd64"}
	ref := func(p testPlugin) string { return "registry.test/plugins/p@" + p.manifest }
	engine := ref(addPluginConfig(t, f.reg, plugin.Config{Name: "codex", Version: "1.0.0", Base: base, Engine: true}))
	node := ref(addPlugin(t, f.reg, "node", plugin.ArtifactType))
	f.sandboxes.objects[ws1].Annotations = listOf(entry("codex", engine, true))
	f.sandboxes.objects[ws2].Annotations = listOf(entry("node", node, true))
	merged := func() []string {
		_, names := f.rt.pluginState(f.machine(t, ws1))
		return names
	}

	f.plugins.sandboxes = unmarkable{f.sandboxes}
	f.settle(t)
	assert.Empty(t, merged(), "without the mark it is not merged")

	f.plugins.sandboxes = f.sandboxes
	f.settle(t)
	assert.Equal(t, []string{"codex"}, merged())
	assert.Equal(t, PluginApplied, f.statuses(t, ws1)[0].State)
	marked := func(ws nodeapi.Sandbox) bool { return workspaceapi.EngineInside(f.sandboxes.objects[ws].Annotations) }
	assert.True(t, marked(ws1))
	assert.False(t, marked(ws2))

	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = "[" + entry("codex", engine, false) + "]"
	f.settle(t)
	assert.Empty(t, merged())
	assert.True(t, marked(ws1), "what was signed in to is still in the VM")
}

// An engine is no part of a template's snapshot, whose Sandboxes would have it before the mark.
func TestBakes_NoEngine(t *testing.T) {
	assert.True(t, bakes(plugin.Config{Services: []string{"dockerd"}}))
	assert.False(t, bakes(plugin.Config{Services: []string{"dockerd"}, Engine: true}))
}

func TestNoSnapshotIsTakenOfASandboxWithAnEngineInside(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "before", "ws-1", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))
	f.sandboxes.objects[ws1].Annotations[workspaceapi.AnnotationEngineInside] = "true"
	f.snapshots.add(sandboxSnapshot("team-a", "after", "ws-1", "u2"))
	require.NoError(t, f.sn.pass(t.Context()))

	assert.True(t, f.snapshots.get(t, "team-a", "before").Ready(), "one from before stays")
	ready := readyOf(f.snapshots.get(t, "team-a", "after"))
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, workspaceapi.ReasonEngineInside, ready.Reason)
	assert.Equal(t, []string{"sandbox-snapshot-u1"}, f.rt.heldSnapshots())
}

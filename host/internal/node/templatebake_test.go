package node

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// bakeFixture is a node whose template lists docker, which starts a service
// and so is baked, and go, of tools only, which is attached after a restore.
type bakeFixture struct {
	rt        *fakeRuntime
	shim      *Shim
	sandboxes *fakeSandboxes
	tmpl      *fakeTemplates
	plugins   *Plugins
	templates *Templates
	dir       string
	docker    testPlugin
	golang    testPlugin
	n         int
}

// newBakeFixture answers the fixture, with extra annotations on its template
// and docker declaring that its service listens on listens.
func newBakeFixture(t *testing.T, extra map[string]string, listens ...string) *bakeFixture {
	t.Helper()
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, newFakeCluster(map[string]*Pod{})))
	reg := &fakeRegistry{blobs: map[string][]byte{}, reads: map[string]int{}}
	f := &bakeFixture{
		rt: rt, shim: shim, sandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{}},
		dir: filepath.Join(t.TempDir(), "plugins"),
		docker: addPluginConfig(t, reg, plugin.Config{
			Name: "docker", Version: "1.0.0", Base: plugin.Base{OSID: "ubuntu", OSVersionID: "24.04", Architecture: "amd64"},
			Services: []string{"dockerd"}, Listens: listens,
		}),
		golang: addPlugin(t, reg, "go", plugin.ArtifactType),
	}
	f.tmpl = &fakeTemplates{annotations: map[string]string{
		workspaceapi.AnnotationTemplateSnapshot: "true",
		annotationPlugins: "[" + entry("docker", "registry.test/plugins/docker@"+f.docker.manifest, true) + "," +
			entry("go", "registry.test/plugins/go@"+f.golang.manifest, true) + "]",
	}}
	maps.Copy(f.tmpl.annotations, extra)
	var err error
	f.plugins, err = NewPlugins(shim, f.sandboxes, f.tmpl, PluginOptions{Registry: reg, Policies: &fakePolicy{}, Dir: f.dir, Endpoint: "https://10.0.0.5:7443", Interval: time.Hour}, testLog())
	require.NoError(t, err)
	rt.set(func() { rt.layerDir = filepath.Join(f.dir, "sha256") })
	f.templates = NewTemplates(shim, f.sandboxes, f.tmpl, TemplateOptions{Plugins: f.plugins}, testLog())
	return f
}

// start runs the Pod of a new Sandbox of the template and answers its
// container.
func (f *bakeFixture) start(t *testing.T) string {
	t.Helper()
	return f.startListing(t, "", nil)
}

// startListing is start with a plugin list of the Sandbox's own, "" for the
// template's, and labels.
func (f *bakeFixture) startListing(t *testing.T, plugins string, labels map[string]string) string {
	t.Helper()
	f.n++
	name := fmt.Sprintf("ws-%d", f.n)
	annotations := map[string]string{annotationTemplateRef: "base"}
	if plugins != "" {
		annotations[annotationPlugins] = plugins
	}
	f.sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: name}] = &SandboxObject{ResourceVersion: "1", Annotations: annotations, Labels: labels}
	id := fmt.Sprintf("sb-%d", f.n)
	startPodNamed(t, f.shim, id, fmt.Sprintf("c-%d", f.n), name, fmt.Sprintf("uid-%d", f.n))
	return id
}

// settle has the plugins reconciled, waiting for the pulls a pass starts.
func (f *bakeFixture) settle(t *testing.T) {
	t.Helper()
	f.plugins.pass(t.Context())
	f.plugins.puller.wait()
	f.plugins.pass(t.Context())
}

// pass makes the template snapshots asked for, waiting for the pulls a pass
// starts.
func (f *bakeFixture) pass(t *testing.T, n int) {
	t.Helper()
	for range n {
		f.templates.pass(t.Context())
		f.plugins.puller.wait()
	}
}

// record answers the template snapshot of the combination, "" for the
// template's own.
func (f *bakeFixture) record(t *testing.T, combination string) (string, *templateSnapshot) {
	t.Helper()
	for key, held := range f.shim.recs.Templates {
		if held.Combination == combination {
			return key, held
		}
	}
	t.Fatalf("no template snapshot of the combination %q", combination)
	return "", nil
}

func (f *bakeFixture) attached(id string) []string {
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	var out []string
	for _, l := range f.rt.layers[id] {
		out = append(out, l.digest)
	}
	return out
}

func (f *bakeFixture) restoredFrom(t *testing.T, id string) string {
	t.Helper()
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	require.Contains(t, f.rt.restores, id, "%s is restored, not booted", id)
	return f.rt.restores[id].GetSnapshotId()
}

func (f *bakeFixture) dockerCombination(t *testing.T) string {
	t.Helper()
	d, err := trust.ParseDigest(f.docker.manifest)
	require.NoError(t, err)
	return "docker@" + d.String()
}

// A combination no template prebakes is restored from the template's own
// snapshot, its plugins attached after, until its third ask in a day, which
// has the node boot the template with the plugins that start services
// merged and snapshot it; later Sandboxes of the combination are restored
// from that snapshot, whose restore attaches the baked layers, and a plugin
// of tools only is no part of the key and is attached after either restore
// (ADR 0122 item 7, ADR 0184).
func TestTemplateSnapshot_BakesACombinationOnItsThirdAskInADay(t *testing.T) {
	f := newBakeFixture(t, nil)
	f.start(t)
	f.settle(t)
	f.pass(t, 1)
	require.Len(t, f.shim.recs.Templates, 1)
	baseKey, base := f.record(t, "")
	assert.Empty(t, base.Plugins, "the template's own snapshot bakes nothing")

	for _, ask := range []int{1, 2, 3} {
		id := f.start(t)
		assert.Equal(t, templateID(baseKey), f.restoredFrom(t, id), "ask %d is restored from the template's own snapshot", ask)
		f.settle(t)
		assert.ElementsMatch(t, []string{f.docker.usr, f.golang.usr}, f.attached(id), "its plugins are attached after the restore")
	}
	assert.Len(t, f.shim.recs.Templates, 1, "nothing is made before the third ask's pass")
	f.pass(t, 1)
	require.Len(t, f.shim.recs.Templates, 2)
	key, held := f.record(t, f.dockerCombination(t))
	assert.False(t, f.shim.recs.Templates[baseKey].Superseded, "the template's own snapshot is another combination's, not superseded")
	require.Len(t, held.Plugins, 1, "the plugin of tools only is not baked")
	assert.Equal(t, "docker", held.Plugins[0].Name)
	assert.Equal(t, []string{f.docker.usr}, held.Plugins[0].Layers)
	assert.Equal(t, uint64(fakeMemory), held.SizeBytes)
	machine := templateID(key)
	assert.Equal(t, []string{"AttachLayer " + machine + " " + f.docker.usr, "ApplyPlugins " + machine},
		filterCalls(f.rt.callsMade(), machine, "AttachLayer", "ApplyPlugins"), "the template's VM merges docker before its snapshot")

	id := f.start(t)
	assert.Equal(t, machine, f.restoredFrom(t, id), "the combination is restored from its own snapshot")
	assert.Equal(t, []string{f.docker.usr}, f.attached(id), "whose restore attaches the baked layer")
	f.settle(t)
	assert.ElementsMatch(t, []string{f.docker.usr, f.golang.usr}, f.attached(id), "the plugin of tools only is attached after")
}

// A combination the template prebakes is made once its plugins are pulled,
// before any Sandbox asks for it, and the first Sandbox of it after is
// restored from its snapshot.
func TestTemplateSnapshot_MakesAPrebakedCombination(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker","go"]]`})
	f.start(t)
	f.settle(t)
	f.pass(t, 3)
	require.Len(t, f.shim.recs.Templates, 2, "the template's own snapshot and the prebaked combination's")
	key, held := f.record(t, f.dockerCombination(t))
	require.Len(t, held.Plugins, 1, "go, of tools only, is listed but not baked")

	id := f.start(t)
	assert.Equal(t, templateID(key), f.restoredFrom(t, id))
	assert.Equal(t, []string{f.docker.usr}, f.attached(id))
}

// Each start of a Sandbox's VM logs where the VM came from: a cold boot, the
// template's own snapshot or a plugin combination's, a warm pool's VM when its
// claim restores it.
func TestTemplateSnapshot_LogsWhatEachVMStartedFrom(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`})
	var logged syncBuffer
	f.shim.log = slog.New(slog.NewJSONHandler(&logged, nil))
	// starts answers the lines logged about where the VM of the Sandbox came from.
	starts := func(sandbox string) []map[string]any {
		var out []map[string]any
		for line := range strings.Lines(logged.String()) {
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			msg, _ := entry["msg"].(string)
			if entry["sandbox"] == sandbox && (strings.HasPrefix(msg, "restored a Sandbox's VM") || strings.HasPrefix(msg, "booted a Sandbox's VM")) {
				assert.Equal(t, "INFO", entry["level"])
				assert.Equal(t, "team-a", entry["namespace"])
				delete(entry, "time")
				delete(entry, "level")
				delete(entry, "namespace")
				delete(entry, "sandbox")
				out = append(out, entry)
			}
		}
		return out
	}
	const restored = "restored a Sandbox's VM from a template snapshot"

	f.start(t)
	assert.Equal(t, []map[string]any{{"msg": "booted a Sandbox's VM cold"}}, starts("ws-1"))
	f.settle(t)
	f.pass(t, 3)
	baseKey, _ := f.record(t, "")
	key, _ := f.record(t, f.dockerCombination(t))
	fromCombination := []map[string]any{{"msg": restored, "source": "combination", "combination": f.dockerCombination(t), "snapshot": templateID(key), "template": "team-a/base"}}

	f.start(t)
	assert.Equal(t, fromCombination, starts("ws-2"))

	f.startListing(t, "[]", nil)
	assert.Equal(t, []map[string]any{{"msg": restored, "source": "template", "snapshot": templateID(baseKey), "template": "team-a/base"}}, starts("ws-3"))

	f.startListing(t, "", map[string]string{labelWarmPool: "h"})
	assert.Empty(t, starts("ws-4"), "a warm pool's VM waits on the node's disk")
	delete(f.sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: "ws-4"}].Labels, labelWarmPool)
	f.templates.pass(t.Context())
	assert.Equal(t, fromCombination, starts("ws-4"))
}

// A combination's snapshot whose baked layer left the plugin cache is not
// restored, the plugin is pulled again, and the snapshot is restored once
// the layer is back; while a template snapshot holds a layer the cache keeps
// it, though no VM and no list uses it (ADR 0184).
func TestTemplateSnapshot_KeepsTheBakedLayersPresent(t *testing.T) {
	f := newBakeFixture(t, map[string]string{workspaceapi.AnnotationPrebake: `[["docker"]]`})
	f.start(t)
	f.settle(t)
	f.pass(t, 3)
	key, _ := f.record(t, f.dockerCombination(t))
	baseKey, _ := f.record(t, "")
	usr, err := trust.ParseDigest(f.docker.usr)
	require.NoError(t, err)

	require.NoError(t, os.Remove(f.plugins.puller.cache.path(usr)))
	f.plugins.puller.forget(f.docker.usr)
	id := f.start(t)
	assert.Equal(t, templateID(baseKey), f.restoredFrom(t, id), "a snapshot whose layer is gone is not restored")
	f.pass(t, 1)
	assert.True(t, f.plugins.puller.cache.has(usr), "the baked plugin is pulled again")
	id = f.start(t)
	assert.Equal(t, templateID(key), f.restoredFrom(t, id))

	f.tmpl.annotations[annotationPlugins] = "[]"
	f.settle(t)
	f.settle(t)
	assert.Empty(t, f.attached(id), "no VM attaches docker any more")
	assert.True(t, f.plugins.puller.cache.has(usr), "the template snapshot's layer stays in the cache")
}

// Past the disk budget the template snapshots asked for least in the last
// day go first, the one used longest ago among equals, and a snapshot a
// container waits to be restored from is kept.
func TestTemplateSnapshot_KeepsWithinTheDiskBudget(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	templates := NewTemplates(shim, &fakeSandboxes{}, fakeTemplates{}, TemplateOptions{DiskBudget: 250}, testLog())
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	templates.now = func() time.Time { return now }
	held := func(key string, used time.Duration) *templateSnapshot {
		rt.set(func() { rt.snapshots[templateID(key)] = "m" })
		return &templateSnapshot{Template: "team-a/base", Handler: testHandler, Snapshot: snapshotRef{ID: templateID(key), Digest: fakeDigest(templateID(key))}, SizeBytes: 100, LastUsed: now.Add(-used)}
	}
	a, b, c, d := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	shim.mu.Lock()
	shim.recs.Templates = map[string]*templateSnapshot{a: held(a, time.Minute), b: held(b, time.Hour), c: held(c, 2*time.Hour), d: held(d, 3*time.Hour)}
	shim.recs.Containers["waiting"] = &container{ID: "waiting", Kind: kindSandbox, FromTemplate: &templateStart{Key: d, Snapshot: shim.recs.Templates[d].Snapshot}, Proc: &process{Status: statusCreated}}
	shim.mu.Unlock()
	templates.asks[a] = []time.Time{now.Add(-time.Hour)}
	templates.asks[b] = []time.Time{now.Add(-time.Hour), now.Add(-2 * time.Hour)}
	templates.asks[c] = []time.Time{now.Add(-25 * time.Hour), now.Add(-26 * time.Hour), now.Add(-time.Hour)}

	templates.keepWithinBudget(t.Context())
	shim.mu.Lock()
	kept := slices.Sorted(maps.Keys(shim.recs.Templates))
	shim.mu.Unlock()
	assert.Equal(t, []string{b, d}, kept, "c's asks over a day ago do not count, and c was used before a; d is waited on")
	assert.Contains(t, rt.callsMade(), "DeleteSnapshot "+templateID(a))
	assert.Contains(t, rt.callsMade(), "DeleteSnapshot "+templateID(c))
}

func TestParsePrebake(t *testing.T) {
	combos, err := parsePrebake(`[["docker"],["docker","node"]]`)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"docker"}, {"docker", "node"}}, combos)
	for _, bad := range []string{`{"docker":true}`, `[[]]`, `[["docker","docker"]]`, `[["a b"]]`, `[["a"]] [["b"]]`, "[" + strings.Repeat(`["a"],`, maxPrebakes) + `["a"]]`} {
		_, err := parsePrebake(bad)
		assert.Error(t, err, bad)
	}
}

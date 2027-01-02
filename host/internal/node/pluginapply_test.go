package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// addPluginOf puts in reg a plugin built for base that needs requires and runs services.
func addPluginOf(t *testing.T, reg *fakeRegistry, name, base string, requires plugin.Requirements, services ...string) testPlugin {
	t.Helper()
	return addPluginConfig(t, reg, plugin.Config{Name: name, Version: "1.0.0", Base: plugin.Base{OSID: base, OSVersionID: "24.04", Architecture: "amd64"}, Requires: requires, Services: services})
}

// addPluginConfig puts in reg a plugin of one usr layer with the config c.
func addPluginConfig(t *testing.T, reg *fakeRegistry, c plugin.Config) testPlugin {
	t.Helper()
	config, err := json.Marshal(c)
	require.NoError(t, err)
	usrBytes := []byte("erofs of " + c.Name)
	p := testPlugin{config: reg.add(config), usr: reg.add(usrBytes)}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"artifactType":  plugin.ArtifactType,
		"config":        map[string]any{"mediaType": plugin.MediaTypeConfig, "digest": p.config, "size": len(config)},
		"layers":        []map[string]any{{"mediaType": plugin.MediaTypeUsrLayer, "digest": p.usr, "size": len(usrBytes)}},
	})
	require.NoError(t, err)
	p.manifest = reg.add(manifest)
	return p
}

func (f *pluginsFixture) state(t *testing.T, name string) pluginStatus {
	t.Helper()
	for _, s := range f.statuses(t, ws1) {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("ws-1 reports no plugin %q", name)
	return pluginStatus{}
}

func (f *pluginsFixture) cached(t *testing.T, digest string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(f.dir, "sha256", strings.TrimPrefix(digest, "sha256:")))
	return err == nil
}

// Each service is given the policy its plugin says, a driver's always where it says none, and a policy
// of a later release is no, which the plugin's status tells.
func TestPlugins_GivesTheGuestEachServicesRestartPolicy(t *testing.T) {
	f := newDevices(t)
	screen := addPluginConfig(t, f.reg, plugin.Config{
		Name: "screen", Version: "1.0.0", Base: plugin.Base{OSID: "ubuntu", OSVersionID: "24.04", Architecture: "amd64"},
		Services: []string{"/usr/bin/Xvfb :1", "/usr/bin/pointerd", "/usr/bin/keyboardd", "/usr/bin/plain", "/usr/bin/newer"},
		Drivers:  json.RawMessage("[" + pointerd + "," + keyboardd + "]"),
		Restart:  map[string]plugin.RestartPolicy{"Xvfb": plugin.RestartOnFailure, "keyboardd": plugin.RestartNo, "newer": "unless-stopped"},
	})
	m := f.machine(t, ws1)
	f.want(t, listed("screen", screen, wantedDevices{aPointer: map[string]any{}, aKeyboard: map[string]any{}}))
	state := f.state(t, "screen")
	assert.Equal(t, PluginApplied, state.State)
	assert.Contains(t, state.Message, `service newer is not started again when it ends: the restart policy "unless-stopped" is not known`)
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	got := map[string]v1alpha2.RestartPolicy{}
	for _, s := range f.rt.merged[m][0].GetServices() {
		got[s.GetName()] = s.GetRestart()
	}
	assert.Equal(t, map[string]v1alpha2.RestartPolicy{
		"Xvfb":      v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE,
		"pointerd":  v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS,
		"keyboardd": v1alpha2.RestartPolicy_RESTART_POLICY_NO,
		"plain":     v1alpha2.RestartPolicy_RESTART_POLICY_NO,
		"newer":     v1alpha2.RestartPolicy_RESTART_POLICY_NO,
	}, got)
}

// A plugin turned on is attached and merged, with its service named by its program; turned off
// it is unmerged and its layer detached; one the guest refuses for its base is Failed while the
// rest of the list is merged; and taking the list off unmerges and detaches everything, after
// which the cache drops the blobs no list and no VM uses.
func TestPlugins_TurnsAPluginOnAndOffAndReportsARefusal(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPluginOf(t, f.reg, "node", "ubuntu", plugin.Requirements{}, "/usr/bin/node-server --port 3000")
	odd := addPluginOf(t, f.reg, "odd", "refuse", plugin.Requirements{})
	nodeRef, oddRef := "registry.test/plugins/node@"+node.manifest, "registry.test/plugins/odd@"+odd.manifest
	m := f.machine(t, ws1)

	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", nodeRef, true), entry("odd", oddRef, true))
	f.settle(t)
	assert.Equal(t, PluginApplied, f.state(t, "node").State)
	odds := f.state(t, "odd")
	assert.Equal(t, PluginFailed, odds.State)
	assert.Equal(t, ReasonBaseMismatch, odds.Reason)
	layers, merged := f.rt.pluginState(m)
	assert.Equal(t, []string{"node"}, merged, "the refused plugin is left out and the rest merged")
	f.rt.mu.Lock()
	services := f.rt.merged[m][0].GetServices()
	f.rt.mu.Unlock()
	require.Len(t, services, 1)
	assert.Equal(t, "node-server", services[0].GetName())
	assert.Equal(t, []string{"/usr/bin/node-server", "--port", "3000"}, services[0].GetArgv())
	assert.Len(t, layers, 1, "the refused plugin's layer is detached")

	applies := f.rt.applies[m]
	calls := applyCalls(f.rt, m)
	f.plugins.pass(t.Context())
	assert.Equal(t, applies, f.rt.applies[m], "an unchanged list is not merged again, which would restart its services")
	assert.Equal(t, calls, applyCalls(f.rt, m), "nor is the refused plugin offered again, which a refusal answers with another merge")
	assert.Equal(t, ReasonBaseMismatch, f.state(t, "odd").Reason, "the refused plugin stays Failed")

	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", nodeRef, false))
	f.plugins.pass(t.Context())
	assert.Equal(t, PluginDisabled, f.state(t, "node").State)
	layers, merged = f.rt.pluginState(m)
	assert.Empty(t, merged, "turned off, it is unmerged")
	assert.Empty(t, layers, "and its layer detached")

	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", nodeRef, true))
	f.plugins.pass(t.Context())
	_, merged = f.rt.pluginState(m)
	assert.Equal(t, []string{"node"}, merged, "turned on again, it is merged again")

	for _, d := range []string{node.manifest, node.config, node.usr} {
		require.True(t, f.cached(t, d), "the control: the cache holds %s while a list uses it", d)
	}
	f.sandboxes.objects[ws1].Annotations = map[string]string{}
	f.plugins.pass(t.Context())
	layers, merged = f.rt.pluginState(m)
	assert.Empty(t, merged)
	assert.Empty(t, layers)
	_, reported := f.sandboxes.objects[ws1].Annotations[AnnotationPluginsStatus]
	assert.False(t, reported)
	f.plugins.pass(t.Context())
	for _, d := range []string{node.manifest, node.config, node.usr} {
		assert.False(t, f.cached(t, d), "%s, which no list and no VM uses, left the cache", d)
	}
}

// The cache keeps a blob while another VM's list uses it, and a turned-off plugin's.
func TestPlugins_KeepsABlobAnotherVMUses(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPluginOf(t, f.reg, "node", "ubuntu", plugin.Requirements{})
	ref := "registry.test/plugins/node@" + node.manifest
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", ref, true))
	f.sandboxes.objects[ws2].Annotations = listOf(entry("node", ref, true))
	f.settle(t)
	f.sandboxes.objects[ws1].Annotations = map[string]string{}
	f.sandboxes.objects[ws2].Annotations = listOf(entry("node", ref, false))
	f.plugins.pass(t.Context())
	f.plugins.pass(t.Context())
	for _, d := range []string{node.manifest, node.config, node.usr} {
		assert.True(t, f.cached(t, d), "ws-2's list still names %s, turned off", d)
		assert.Equal(t, 1, f.reg.readsOf(d), "%s is not read from the registry again", d)
	}
}

// A plugin that needs nested virtualization is RestartRequired and not merged; a new value of
// restart-requested restarts the VM once with it, records the value in restart-observed, and
// the plugin is then merged. The container is not taken as ended by the restart.
func TestPlugins_RestartsTheVMOncePerRequestWithTheHardwareItsPluginsNeed(t *testing.T) {
	f := newPlugins(t, nil, nil)
	kvm := addPluginOf(t, f.reg, "kvm", "ubuntu", plugin.Requirements{NestedVirtualization: true})
	gpu := addPluginOf(t, f.reg, "gpu", "ubuntu", plugin.Requirements{GPU: true})
	m := f.machine(t, ws1)
	f.sandboxes.objects[ws1].Annotations = listOf(entry("kvm", "registry.test/plugins/kvm@"+kvm.manifest, true), entry("gpu", "registry.test/plugins/gpu@"+gpu.manifest, true))
	f.settle(t)
	s := f.state(t, "kvm")
	assert.Equal(t, PluginRestartRequired, s.State)
	assert.Equal(t, ReasonNeedsHardware, s.Reason)
	assert.Equal(t, PluginRestartRequired, f.state(t, "gpu").State)
	_, merged := f.rt.pluginState(m)
	assert.Empty(t, merged)
	assert.Equal(t, metav1.ConditionFalse, f.condition(t, ws1).Status)

	f.sandboxes.objects[ws1].Annotations[AnnotationRestartRequested] = "2026-12-19T10:00:00Z"
	f.plugins.pass(t.Context())
	assert.Equal(t, "2026-12-19T10:00:00Z", f.sandboxes.objects[ws1].Annotations[AnnotationRestartObserved])
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state(m))
	f.rt.mu.Lock()
	nested := f.rt.hardware[m].GetNestedVirtualization()
	f.rt.mu.Unlock()
	assert.True(t, nested, "the restart gave the VM nested virtualization")
	assert.Equal(t, PluginApplied, f.state(t, "kvm").State)
	gpus := f.state(t, "gpu")
	assert.Equal(t, PluginRestartRequired, gpus.State, "a GPU is not given by this runtime yet")
	assert.Contains(t, gpus.Message, "cannot give a VM yet")
	_, merged = f.rt.pluginState(m)
	assert.Equal(t, []string{"kvm"}, merged)

	stops := countCalls(f.rt.callsMade(), "StopMachine "+m)
	assert.Equal(t, 1, stops)
	f.plugins.pass(t.Context())
	assert.Equal(t, stops, countCalls(f.rt.callsMade(), "StopMachine "+m), "one value restarts the VM once")
	held := f.plugins.shim.heldVMs()[ws1]
	assert.False(t, held.stopped, "the shim did not take the restart for the container's end")
}

// A computer of one host keeps its Machine when its VM ends, whose next guest has merged nothing.
func TestPlugins_AVMStartedAgainMergesItsListAgain(t *testing.T) {
	rt, shim := runningPodVM(t)
	reg := &fakeRegistry{blobs: map[string][]byte{}, reads: map[string]int{}}
	node := addPluginOf(t, reg, "node", "ubuntu", plugin.Requirements{})
	f := &pluginsFixture{
		rt: rt, reg: reg, dir: filepath.Join(t.TempDir(), "plugins"),
		sandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {ResourceVersion: "1", Annotations: map[string]string{annotationTemplateRef: "base"}}}},
	}
	var err error
	f.plugins, err = NewPlugins(shim, f.sandboxes, nil, PluginOptions{Registry: reg, Policies: &fakePolicy{}, Dir: f.dir, Interval: time.Hour}, testLog())
	require.NoError(t, err)
	rt.set(func() { rt.layerDir = filepath.Join(f.dir, "sha256") })
	f.settle(t)
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationPluginsStatus, "one host has no SandboxTemplate to take a list from")

	f.sandboxes.objects[ws1].Annotations = listOf(`{"name": "node", "container": "ws", "ref": "registry.test/plugins/node@` + node.manifest + `"}`)
	f.settle(t)
	require.Equal(t, PluginApplied, f.state(t, "node").State, f.state(t, "node").Message)
	f.settle(t)
	require.Equal(t, 1, applyCalls(rt, "vm-1"), "the control: a list is merged once")

	rt.setState("vm-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, shim, "vm-1", PhaseEnded)
	require.NoError(t, shim.StartAgain(t.Context(), "vm-1"))
	require.NoError(t, shim.StartAgain(t.Context(), "c-1"))
	f.settle(t)
	assert.Equal(t, 2, applyCalls(rt, "vm-1"))
	assert.Equal(t, PluginApplied, f.state(t, "node").State)
	f.settle(t)
	assert.Equal(t, 2, applyCalls(rt, "vm-1"))
}

// A Sandbox another writer changed while the VM restarted makes the write of the value observed a
// conflict; the next pass writes it and does not restart the VM again.
func TestPlugins_RestartsOnceWhenTheObservedWriteConflicts(t *testing.T) {
	f := newPlugins(t, map[string]string{}, nil)
	m := f.machine(t, ws1)
	f.sandboxes.objects[ws1].Annotations[AnnotationRestartRequested] = "1"
	f.plugins.sandboxes = conflictOnce{fakeSandboxes: f.sandboxes}
	f.plugins.pass(t.Context())
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationRestartObserved, "the conflicting write did not land")
	assert.Equal(t, 1, countCalls(f.rt.callsMade(), "StopMachine "+m))

	f.plugins.sandboxes = f.sandboxes
	f.plugins.pass(t.Context())
	assert.Equal(t, "1", f.sandboxes.objects[ws1].Annotations[AnnotationRestartObserved], "the next pass writes it")
	assert.Equal(t, 1, countCalls(f.rt.callsMade(), "StopMachine "+m), "one value restarts the VM once")
}

// While the node agent restarts a VM the watch does not look at it, and a state read before or
// during the restart is not taken as the container's end; the control, a read with no restart
// since, is.
func TestShim_TheWatchSkipsAVMTheNodeAgentRestarts(t *testing.T) {
	f := newPlugins(t, nil, nil)
	s := f.plugins.shim
	h := s.heldVMs()[ws1]
	_, before, awake := s.awakeMachine(h.key)
	require.True(t, awake)
	assert.False(t, s.movedOn(h.key, h.machineID, before), "the control: no restart since the read")

	s.mu.Lock()
	s.restarts[h.machineID]++
	s.mu.Unlock()
	_, during, awake := s.awakeMachine(h.key)
	assert.False(t, awake, "a VM being restarted is not looked at")
	assert.True(t, s.movedOn(h.key, h.machineID, before), "a read before the restart is not the container's end")
	s.mu.Lock()
	s.restarts[h.machineID]++
	s.mu.Unlock()
	assert.True(t, s.movedOn(h.key, h.machineID, during), "nor is a read during it, after it ended")
}

// A runtime that cannot give nested virtualization has the VM started without it, the value
// recorded, and the plugin Failed rather than asking for another restart.
func TestPlugins_ReportsHardwareTheRuntimeRefusesAtTheRestart(t *testing.T) {
	f := newPlugins(t, nil, nil)
	f.rt.set(func() { f.rt.noNested = true })
	kvm := addPluginOf(t, f.reg, "kvm", "ubuntu", plugin.Requirements{NestedVirtualization: true})
	m := f.machine(t, ws1)
	f.sandboxes.objects[ws1].Annotations = listOf(entry("kvm", "registry.test/plugins/kvm@"+kvm.manifest, true))
	f.sandboxes.objects[ws1].Annotations[AnnotationRestartRequested] = "1"
	f.settle(t)
	assert.Equal(t, "1", f.sandboxes.objects[ws1].Annotations[AnnotationRestartObserved])
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state(m), "the VM runs again without the hardware")
	s := f.state(t, "kvm")
	assert.Equal(t, PluginFailed, s.State)
	assert.Equal(t, ReasonHardwareUnsupported, s.Reason)
}

// A VM whose Guest Agent does not state plugins/v1 reports its plugins RestartRequired and is
// not asked to apply them; the control, the other VM, applies the same plugin.
func TestPlugins_AnAgentWithoutPluginsIsRestartRequired(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPluginOf(t, f.reg, "node", "ubuntu", plugin.Requirements{})
	ref := "registry.test/plugins/node@" + node.manifest
	m1, m2 := f.machine(t, ws1), f.machine(t, ws2)
	f.rt.mu.Lock()
	f.rt.noPlugins[m1] = true
	f.rt.mu.Unlock()
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", ref, true))
	f.sandboxes.objects[ws2].Annotations = listOf(entry("node", ref, true))
	f.settle(t)
	s := f.state(t, "node")
	assert.Equal(t, PluginRestartRequired, s.State)
	assert.Equal(t, ReasonAgentLacksPlugins, s.Reason)
	assert.Zero(t, countCalls(f.rt.callsMade(), "ApplyPlugins "+m1))
	_, merged := f.rt.pluginState(m2)
	assert.Equal(t, []string{"node"}, merged, "the control VM merges it")
}

func countCalls(calls []string, call string) int {
	return len(slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return c != call }))
}

// applyCalls counts the Apply plugins calls made on machine, refused or not.
func applyCalls(rt *fakeRuntime, machine string) int {
	return len(slices.DeleteFunc(rt.callsMade(), func(c string) bool { return c != "ApplyPlugins "+machine }))
}

// A list whose merge failed may have been merged, so the next list is sent
// though it is the one merged before.
func TestPlugins_AListTakenBackAfterAFailedMergeIsMergedAgain(t *testing.T) {
	f := newPlugins(t, nil, nil)
	a, b := addPluginOf(t, f.reg, "a", "ubuntu", plugin.Requirements{}), addPluginOf(t, f.reg, "b", "ubuntu", plugin.Requirements{})
	ref := func(name string, p testPlugin) string {
		return entry(name, "ghcr.io/garamsh/plugins/"+name+"@"+p.manifest, true)
	}
	f.sandboxes.objects[ws1].Annotations = listOf(ref("a", a))
	f.settle(t)
	require.Equal(t, PluginApplied, f.state(t, "a").State)
	id := f.machine(t, ws1)

	f.rt.set(func() { f.rt.cutApplies["b"] = true })
	f.sandboxes.objects[ws1].Annotations[AnnotationPlugins] = listOf(ref("a", a), ref("b", b))[AnnotationPlugins]
	f.settle(t)
	require.Equal(t, PluginFailed, f.state(t, "b").State)
	_, merged := f.rt.pluginState(id)
	require.Equal(t, []string{"a", "b"}, merged, "the setup: the guest merged what the call did not wait for")

	f.sandboxes.objects[ws1].Annotations[AnnotationPlugins] = listOf(ref("a", a))[AnnotationPlugins]
	f.plugins.pass(t.Context())
	layers, merged := f.rt.pluginState(id)
	assert.Equal(t, []string{"a"}, merged)
	assert.Equal(t, PluginApplied, f.state(t, "a").State)
	assert.Len(t, layers, 1, "b's layer is detached")

	f.rt.mu.Lock()
	applies := f.rt.applies[id]
	f.rt.mu.Unlock()
	f.plugins.pass(t.Context())
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	assert.Equal(t, applies, f.rt.applies[id], "once merged it is not sent again")
}

// A container that only a failed list named has its plugins unmerged too, over
// however many lists fail.
func TestPlugins_AFailedMergeIsTakenOffEachContainerItNamed(t *testing.T) {
	f := newPlugins(t, nil, nil)
	var entries []string
	for _, name := range []string{"a", "b", "c"} {
		p := addPluginOf(t, f.reg, name, "ubuntu", plugin.Requirements{})
		entries = append(entries, entry(name, "ghcr.io/garamsh/plugins/"+name+"@"+p.manifest, true))
	}
	f.sandboxes.objects[ws1].Annotations = listOf(entries...)
	f.settle(t)
	list, err := parsePlugins(f.sandboxes.objects[ws1].Annotations[AnnotationPlugins])
	require.NoError(t, err)
	pulled := map[string]readyPlugin{} // by the container each is for
	for i, container := range []string{"main", "one", "two"} {
		p, failure, done := f.plugins.puller.outcome(t.Context(), list[i])
		require.True(t, done)
		require.Nil(t, failure)
		pulled[container] = readyPlugin{want: list[i], pulled: p}
	}
	id := f.machine(t, ws1)
	h := f.plugins.shim.heldVMs()[ws1]
	h.main, h.layout, h.running = "main", nil, map[string]string{"main": "c-main", "one": "c-one", "two": "c-two"}
	vm := &pluginVM{machineID: id, refused: map[string]string{}, into: map[string]bool{}}
	apply := func(in ...string) PluginState {
		var ready []readyPlugin
		statuses := make([]pluginStatus, len(in))
		for i, container := range in {
			r := pulled[container]
			r.at, r.want.Container = i, container
			ready = append(ready, r)
		}
		f.plugins.applyPlugins(t.Context(), h, vm, ready, statuses, nil)
		return statuses[0].State
	}
	mergedIn := func(container string) []string {
		f.rt.mu.Lock()
		defer f.rt.mu.Unlock()
		return f.rt.mergedIn[id+"/"+container]
	}
	require.Equal(t, PluginApplied, apply("main"))
	f.rt.set(func() { f.rt.cutApplies["b"], f.rt.cutApplies["c"] = true, true })
	require.Equal(t, PluginFailed, apply("main", "one"))
	require.Equal(t, PluginFailed, apply("main", "two"))
	require.Equal(t, []string{"c"}, mergedIn("c-two"), "the setup")

	require.Equal(t, PluginApplied, apply("main"))
	assert.Equal(t, []string{"a"}, mergedIn("c-main"))
	assert.Empty(t, mergedIn("c-one"))
	assert.Empty(t, mergedIn("c-two"))
}

package node

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// What follows makes one look of a loop and waits for the works it started, as
// the tests of what a loop does want it.

func (p *Plugins) pass(ctx context.Context) {
	p.look(ctx)
	p.works.wait()
	p.reclaim()
}

func (p *IdlePauser) pass(ctx context.Context) {
	p.look(ctx)
	p.pauses.wait()
}

func (r *Reporter) report(ctx context.Context) {
	r.look(ctx)
	r.works.wait()
}

func (s *Snapshotter) pass(ctx context.Context) error {
	defer s.works.wait()
	return s.look(ctx)
}

// soon waits for what comes at once.
func soon(t *testing.T, what string, is func() bool) {
	t.Helper()
	require.Eventually(t, is, 10*time.Second, 5*time.Millisecond, what)
}

// runs has run go on until the test ends, and answers what ends it, which fails
// the test when it does not end.
func runs(t *testing.T, run func(context.Context)) (end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); run(ctx) }()
	end = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			assert.Fail(t, "it does not end with its context")
		}
	}
	t.Cleanup(end)
	return end
}

func TestApart_OneKeysWorksNeverOverlapAndAnothersRunBeside(t *testing.T) {
	var a apart[string]
	hold := make(chan struct{})
	var ran atomic.Int32
	a.start("one", func() { <-hold; ran.Add(1) })
	a.start("one", func() { ran.Add(100) })
	assert.True(t, a.busy("one"))
	other := make(chan struct{})
	a.start("two", func() { close(other) })
	<-other
	close(hold)
	a.wait()
	assert.EqualValues(t, 1, ran.Load())
	assert.False(t, a.busy("one"))
	a.start("one", func() { ran.Add(1) })
	a.wait()
	assert.EqualValues(t, 2, ran.Load(), "an ended work makes room for the next")
}

func TestPlugins_EachSandboxIsLookedAfterOnItsOwn(t *testing.T) {
	for _, call := range []string{"InspectMachine", "AttachLayer", "ApplyPlugins"} {
		t.Run(call, func(t *testing.T) {
			f := newPlugins(t, map[string]string{}, map[string]string{})
			node := addPlugin(t, f.reg, "node", plugin.ArtifactType)
			list := fmt.Sprintf(`[{"name":"node","ref":"ghcr.io/garamsh/plugins/node@%s"}]`, node.manifest)
			f.sandboxes.objects[ws1].Annotations[annotationPlugins] = list
			f.sandboxes.objects[ws2].Annotations[annotationPlugins] = list
			f.plugins.interval = 10 * time.Millisecond
			one := call + " " + f.machine(t, ws1)
			f.rt.silence(one)
			end := runs(t, f.plugins.Run)

			applied := func() bool {
				obj, err := f.sandboxes.Sandbox(t.Context(), ws2)
				return err == nil && strings.Contains(obj.Annotations[AnnotationPluginsStatus], string(PluginApplied))
			}
			soon(t, "ws-2 has its plugin", applied)
			soon(t, "ws-1's VM is asked", func() bool { return f.rt.askedOf(one) > 0 })
			reads, others := f.sandboxes.readsOf(ws1), f.sandboxes.readsOf(ws2)
			soon(t, "ws-2 is looked at again", func() bool { return f.sandboxes.readsOf(ws2) > others+3 })
			assert.Equal(t, reads, f.sandboxes.readsOf(ws1), "ws-1 has one work at a time")
			end()
		})
	}
}

func TestPlugins_AReclaimKeepsWhatAWorkUsesAndRemovesTheRest(t *testing.T) {
	f := newPlugins(t, map[string]string{}, map[string]string{})
	held, left := addPluginOf(t, f.reg, "held", "ubuntu", plugin.Requirements{}), addPluginOf(t, f.reg, "left", "ubuntu", plugin.Requirements{})
	want := func(name string, p testPlugin) string {
		return fmt.Sprintf(`[{"name":%q,"ref":"ghcr.io/garamsh/plugins/%s@%s"}]`, name, name, p.manifest)
	}
	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = want("held", held)
	f.sandboxes.objects[ws2].Annotations[annotationPlugins] = want("left", left)
	speak := f.rt.silence("AttachLayer " + f.machine(t, ws1))
	gate := make(chan struct{})
	f.reg.gate = gate
	f.plugins.look(t.Context())
	f.plugins.works.wait()
	close(gate)
	f.plugins.puller.wait()
	f.plugins.reclaim() // which finds both in use
	f.plugins.look(t.Context())
	soon(t, "ws-1's VM is asked", func() bool { return f.rt.askedOf("AttachLayer "+f.machine(t, ws1)) == 1 })
	soon(t, "ws-2's work ends", func() bool { return !f.plugins.works.busy(ws2) })
	f.plugins.reclaim()

	// Both lists are taken off while ws-1's work goes on.
	for _, sandbox := range []*SandboxObject{f.sandboxes.objects[ws1], f.sandboxes.objects[ws2]} {
		f.sandboxes.mu.Lock()
		delete(sandbox.Annotations, annotationPlugins)
		f.sandboxes.mu.Unlock()
	}
	soon(t, "the blobs of ws-2's plugin leave the cache", func() bool {
		f.plugins.look(t.Context())
		time.Sleep(10 * time.Millisecond)
		f.plugins.reclaim()
		return !f.cached(t, left.usr) && !f.cached(t, left.manifest)
	})
	for _, d := range []string{held.manifest, held.config, held.usr} {
		assert.True(t, f.cached(t, d), "the work of ws-1 uses it")
	}

	speak()
	f.plugins.works.wait()
	f.plugins.pass(t.Context())
	f.plugins.pass(t.Context())
	assert.False(t, f.cached(t, held.usr), "nothing uses it once the work ended and its list is gone")
}

func TestPlugins_AReclaimWaitsForAListThatWasNotRead(t *testing.T) {
	f := newPlugins(t, map[string]string{}, map[string]string{})
	digest := "sha256:" + strings.Repeat("a", 64)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "sha256", strings.Repeat("a", 64)), nil, 0o600))
	f.plugins.known[digest] = true
	f.plugins.reclaim()
	assert.True(t, f.cached(t, digest), "no list was read yet")
	f.plugins.pass(t.Context())
	assert.False(t, f.cached(t, digest))
}

func TestReporter_EachSandboxIsReportedOnItsOwn(t *testing.T) {
	r, rt, sandboxes, _ := newReporter(t)
	startPodNamed(t, r.shim, "pod-2", "ctr-2", "ws-2", "uid-2")
	sandboxes.objects[ws2] = &SandboxObject{ResourceVersion: "1", Annotations: map[string]string{}}
	r.interval = 10 * time.Millisecond
	rt.silence("InspectMachine pod-1")
	runs(t, r.Run)
	soon(t, "ws-2 is reported on", func() bool {
		obj, err := sandboxes.Sandbox(t.Context(), ws2)
		return err == nil && meta.FindStatusCondition(obj.Conditions, ConditionGuestReady) != nil
	})
	looks := rt.askedOf("InspectMachine pod-2")
	soon(t, "ws-2 is looked at again", func() bool { return rt.askedOf("InspectMachine pod-2") > looks+20 })
	assert.LessOrEqual(t, rt.askedOf("InspectMachine pod-1"), 2, "ws-1 has one work at a time, beside the watch of its Machine")
}

func TestIdlePauser_EachVMIsPausedOnItsOwn(t *testing.T) {
	_, rt, _, shim := newNodeAPIWith(t, cleanPods())
	startPodNamed(t, shim, "pod-2", "ctr-2", "ws-2", "uid-2")
	p := NewIdlePauser(shim, time.Nanosecond, 10*time.Millisecond, testLog())
	rt.silence("PauseMachine pod-1")
	runs(t, p.Run)
	soon(t, "ws-2's VM is paused", func() bool { return rt.state("pod-2") == v1alpha2.MachineState_MACHINE_STATE_PAUSED })
	soon(t, "ws-1's VM is asked", func() bool { return rt.askedOf("PauseMachine pod-1") == 1 })
}

func TestSnapshotter_EachSnapshotIsTakenOnItsOwn(t *testing.T) {
	first, second := sandboxSnapshot("team-a", "snap-1", "ws-1", "s-1"), sandboxSnapshot("team-a", "snap-2", "ws-2", "s-2")
	f := newSnapshotFixture(t, first, second)
	require.NoError(t, f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2"))
	f.sandboxes.objects[ws2] = &SandboxObject{ResourceVersion: "1", Annotations: map[string]string{}}
	f.sn.interval = 10 * time.Millisecond
	f.rt.silence("SnapshotMachine pod-1")
	runs(t, f.sn.Run)
	soon(t, "ws-2's snapshot is taken", func() bool {
		all, err := f.snapshots.SandboxSnapshots(t.Context())
		require.NoError(t, err)
		for _, s := range all {
			if s.Name == "snap-2" {
				return meta.IsStatusConditionTrue(s.Status.Conditions, workspaceapi.ConditionReady)
			}
		}
		return false
	})
	soon(t, "ws-1's VM is asked", func() bool { return f.rt.askedOf("SnapshotMachine pod-1") == 1 })
}

func TestEgress_AsksTheVMsForTheirAddressesSideBySide(t *testing.T) {
	e, _, _, rt := newEgress(t, "web")
	startPodNamed(t, e.shim, "pod-2", "ctr-2", "ws-2", "uid-2")
	rt.set(func() { rt.inspect["pod-2"] = &v1alpha2.Machine{Addresses: []string{"10.77.0.9/24"}} })
	speakOne, speakTwo := rt.silence("InspectMachine pod-1"), rt.silence("InspectMachine pod-2")
	read := make(chan map[string]vmSource, 1)
	go func() { read <- e.sourcesOf(t.Context(), e.shim.heldVMs()) }()
	// The watch of each Machine asks once as well.
	soon(t, "both are asked before one has answered", func() bool {
		return rt.askedOf("InspectMachine pod-1") == 2 && rt.askedOf("InspectMachine pod-2") == 2
	})
	speakOne()
	speakTwo()
	sources := <-read
	assert.Equal(t, vmAddress, sources["uid-1"].addr)
	assert.Equal(t, netip.MustParseAddr("10.77.0.9"), sources["uid-2"].addr)
}

func TestTemplates_EachClaimedSandboxIsRestoredOnItsOwn(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, newFakeCluster(map[string]*Pod{})))
	of := func(labels map[string]string) *SandboxObject {
		return &SandboxObject{ResourceVersion: "1", Annotations: map[string]string{annotationTemplateRef: "base"}, Labels: labels}
	}
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: of(nil)}}
	for _, name := range []string{"pool-1", "pool-2"} {
		sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: name}] = of(map[string]string{labelWarmPool: "h"})
	}
	templates := NewTemplates(shim, sandboxes, fakeTemplates{map[string]string{workspaceapi.AnnotationTemplateSnapshot: "true"}}, TemplateOptions{Interval: 10 * time.Millisecond}, slog.New(slog.DiscardHandler))
	startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
	templates.pass(t.Context())
	startPodNamed(t, shim, "sb-p1", "c-p1", "pool-1", "uid-p1")
	startPodNamed(t, shim, "sb-p2", "c-p2", "pool-2", "uid-p2")
	require.Len(t, templates.pooled(), 2)

	for _, name := range []string{"pool-1", "pool-2"} {
		delete(sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: name}].Labels, labelWarmPool)
	}
	rt.silence("RestoreMachine sb-p1-r1")
	runs(t, templates.Run)
	soon(t, "the second is restored", func() bool { return rt.exists("sb-p2-r1") })
	soon(t, "the first is asked", func() bool { return rt.askedOf("RestoreMachine sb-p1-r1") == 1 })
}

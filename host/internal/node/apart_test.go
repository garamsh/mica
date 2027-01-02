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
	"k8s.io/apimachinery/pkg/api/resource"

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

func (d *DiskSleeper) pass(ctx context.Context) {
	d.repair(ctx)
	d.repairs.wait()
	d.look(ctx)
}

func (r *Reclaimer) pass(ctx context.Context) {
	r.look(ctx)
	r.works.wait()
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
			f.sandboxes.objects[ws1].Annotations[AnnotationPlugins] = list
			f.sandboxes.objects[ws2].Annotations[AnnotationPlugins] = list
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
	f.sandboxes.objects[ws1].Annotations[AnnotationPlugins] = want("held", held)
	f.sandboxes.objects[ws2].Annotations[AnnotationPlugins] = want("left", left)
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
		delete(sandbox.Annotations, AnnotationPlugins)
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

func TestDiskSleeper_MovesAVMToTheDiskWhateverAnotherAnswers(t *testing.T) {
	setup := func(t *testing.T) (*fakeRuntime, *Shim, *DiskSleeper) {
		_, rt, _, shim := newNodeAPIWith(t, cleanPods())
		startPodNamed(t, shim, "pod-2", "ctr-2", "ws-2", "uid-2")
		rt.set(func() { rt.machines["pod-2"] = v1alpha2.MachineState_MACHINE_STATE_PAUSED })
		return rt, shim, NewDiskSleeper(shim, DiskSleeperOptions{After: time.Nanosecond, Interval: 10 * time.Millisecond}, testLog())
	}

	t.Run("one that is awake", func(t *testing.T) {
		rt, _, d := setup(t)
		rt.silence("InspectMachine pod-1")
		runs(t, d.Run)
		soon(t, "ws-2's VM is on the disk", func() bool { return !rt.exists("pod-2") })
	})

	t.Run("one that is being turned", func(t *testing.T) {
		rt, shim, d := setup(t)
		shim.sleep.paused("pod-1", "asked")
		rt.set(func() { rt.machines["pod-1"] = v1alpha2.MachineState_MACHINE_STATE_PAUSED })
		turned := shim.sleep.turning("pod-1")
		runs(t, d.Run)
		soon(t, "ws-2's VM is on the disk", func() bool { return !rt.exists("pod-2") })
		assert.True(t, rt.exists("pod-1"))
		turned()
		soon(t, "ws-1's VM follows once it is let go", func() bool { return !rt.exists("pod-1") })
	})

	t.Run("one whose old snapshot is deleted", func(t *testing.T) {
		rt, shim, d := setup(t)
		shim.update("pod-1", func(c *container) { c.StaleSnapshots = []snapshotRef{{ID: "pod-1-s0"}} })
		speak := rt.silence("DeleteSnapshot pod-1-s0")
		runs(t, d.Run)
		soon(t, "ws-2's VM is on the disk", func() bool { return !rt.exists("pod-2") })
		assert.Len(t, record(t, shim, "pod-1").StaleSnapshots, 1)
		speak()
		soon(t, "the snapshot is dropped", func() bool { return len(record(t, shim, "pod-1").StaleSnapshots) == 0 })
	})

	t.Run("one a restart left half way", func(t *testing.T) {
		rt, shim, d := setup(t)
		shim.update("pod-1", func(c *container) {
			c.Disk = &diskSleep{Snapshot: snapshotRef{ID: "pod-1-s0"}, Restoring: "pod-1-r1", Ended: true}
		})
		rt.silence("InspectMachine pod-1-r1")
		runs(t, d.Run)
		soon(t, "ws-2's VM is on the disk", func() bool { return !rt.exists("pod-2") })
		soon(t, "ws-1's VM is asked", func() bool { return rt.askedOf("InspectMachine pod-1-r1") == 1 })
	})
}

// What the VMs on the wake reserve need is counted over all of them and once for
// each, whatever is under way for one VM.
func TestDiskSleeper_CoversTheReserveBesideARepair(t *testing.T) {
	_, rt, _, shim := newNodeAPIWith(t, cleanPods())
	clock := newTestClock()
	shim.sleep.now = clock.now
	for _, n := range []string{"2", "3", "4", "5"} {
		startPodNamed(t, shim, "pod-"+n, "ctr-"+n, "ws-"+n, "uid-"+n)
	}
	d := NewDiskSleeper(shim, DiskSleeperOptions{Interval: time.Hour}, testLog())
	// ws-3, ws-4 and ws-5 sleep in memory, ws-3 longest.
	asleep := []string{"pod-3", "pod-4", "pod-5"}
	for _, key := range asleep {
		rt.set(func() { rt.machines[key] = v1alpha2.MachineState_MACHINE_STATE_PAUSED })
		shim.sleep.paused(key, "asked")
		clock.advance(time.Minute)
	}
	inMemory := func() (left []string) {
		for _, key := range asleep {
			if rt.exists(key) {
				left = append(left, key)
			}
		}
		return left
	}
	// ws-1 woke with no record of it, and ws-2 woke onto the reserve.
	shim.update("pod-1", func(c *container) {
		c.Disk = &diskSleep{Snapshot: snapshotRef{ID: "pod-1-s0"}, Restoring: "pod-1-r1", Ended: true, MemoryBytes: fakeMemory}
		c.Memory = &podMemory{Shrunk: true}
	})
	rt.set(func() { rt.machines["pod-1-r1"] = v1alpha2.MachineState_MACHINE_STATE_RUNNING })
	shim.update("pod-2", func(c *container) { c.Memory = &podMemory{Shrunk: true, Reserve: fakeMemory} })
	speak := rt.silence("InspectMachine pod-1-r1")

	for range 3 {
		d.repair(t.Context())
		d.look(t.Context())
	}
	require.True(t, d.repairs.busy(ws1), "the setup: ws-1 is still repaired")
	assert.Equal(t, []string{"pod-4", "pod-5"}, inMemory(), "the longest sleeper alone makes room for ws-2, once")
	assert.True(t, record(t, shim, "pod-2").Memory.Covered)

	speak()
	d.repairs.wait()
	require.Equal(t, uint64(fakeMemory), record(t, shim, "pod-1").Memory.Reserve, "the setup: ws-1 is on the reserve")
	for range 3 {
		d.pass(t.Context())
	}
	assert.Equal(t, []string{"pod-5"}, inMemory(), "the next makes room for ws-1, once")
	assert.True(t, record(t, shim, "pod-1").Memory.Covered)
}

// The request of a VM that runs, and that the records take to be on the disk, is
// not shrunk under it.
func TestDiskSleeper_ShrinksNoRequestWhileTheVMIsRepaired(t *testing.T) {
	cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
	_, rt, _, shim := newNodeAPIWith(t, cluster)
	d := NewDiskSleeper(shim, DiskSleeperOptions{SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())
	shim.update("pod-1", func(c *container) {
		c.Disk = &diskSleep{Snapshot: snapshotRef{ID: "pod-1-s0"}, Restoring: "pod-1-r1", Ended: true}
	})
	speak := rt.silence("InspectMachine pod-1-r1")
	d.repair(t.Context())
	d.look(t.Context())
	assert.Equal(t, "1Gi", cluster.request("team-a/ws-1"))
	speak()
	d.pass(t.Context())
	assert.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "no restore had made a VM, so it is on the disk")
}

func TestReclaimer_EachReclaimIsOnItsOwnAndCountsOnce(t *testing.T) {
	f := newReclaimFixture(t, templateStore{})
	lost := []string{"lost-1", "lost-2"}
	for _, id := range lost {
		f.machine(id, map[string]string{annotationSandboxID: "sb-lost"})
	}
	f.passAt(t, 0)
	speak := f.rt.silence("StopMachine lost-1")
	f.clock = f.clock.Add(testGrace)
	f.r.look(t.Context())
	soon(t, "lost-2 is reclaimed", func() bool { return !f.rt.exists("lost-2") && len(f.events.recorded()) == 1 })
	soon(t, "lost-1 is asked to stop", func() bool { return f.rt.askedOf("StopMachine lost-1") == 1 })
	f.r.look(t.Context())
	speak()
	f.r.works.wait()
	assert.Equal(t, 1, f.rt.askedOf("StopMachine lost-1"), "a reclaim under way is not started again")
	assert.False(t, f.rt.exists("lost-1"))
	f.passAt(t, testGrace+time.Minute)
	assert.Len(t, f.events.recorded(), 2, "each is reclaimed once")
	_, reclaimed := f.r.diskUsage()
	assert.EqualValues(t, 2, reclaimed[holderMachine])
}

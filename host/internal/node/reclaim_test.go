package node

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeEvents records each Node event.
type fakeEvents struct {
	mu     sync.Mutex
	events []string
}

func (f *fakeEvents) RecordNodeEvent(_ context.Context, node, reason, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, node+" "+reason+": "+message)
	return nil
}

func (f *fakeEvents) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// templateStore answers the SandboxTemplates it holds by namespace/name.
type templateStore map[string]TemplateObject

func (f templateStore) SandboxTemplate(_ context.Context, namespace, name string) (TemplateObject, error) {
	t, ok := f[namespace+"/"+name]
	if !ok {
		return TemplateObject{}, ErrTemplateNotFound
	}
	return t, nil
}

// reclaimFixture runs Pods team-a/ws-1 (sb-1, c-1) and team-a/ws-2 (sb-2,
// c-2) on a node whose Reclaimer's grace is ten minutes and whose clock the
// test moves.
type reclaimFixture struct {
	rt        *fakeRuntime
	shim      *Shim
	cluster   *fakeCluster
	snapshots *fakeSnapshots
	events    *fakeEvents
	r         *Reclaimer
	clock     time.Time
}

const testGrace = 10 * time.Minute

func newReclaimFixture(t *testing.T, templates templateStore, snaps ...*workspaceapi.SandboxSnapshot) *reclaimFixture {
	t.Helper()
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	f := &reclaimFixture{
		rt: rt, shim: shim, snapshots: newFakeSnapshots(snaps...), events: &fakeEvents{},
		cluster: newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi"), "team-a/ws-2": podWithMemory("uid-2", "1Gi")}),
		clock:   time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC),
	}
	r, err := NewReclaimer(shim, f.cluster, f.snapshots, templates, f.events, ReclaimOptions{Grace: testGrace, Node: testNode}, testLog())
	require.NoError(t, err)
	r.now = func() time.Time { return f.clock }
	f.r = r
	startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
	startPodNamed(t, shim, "sb-2", "c-2", "ws-2", "uid-2")
	return f
}

// passAt moves the clock to after since the start and makes a pass.
func (f *reclaimFixture) passAt(t *testing.T, after time.Duration) {
	t.Helper()
	f.clock = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC).Add(after)
	f.r.pass(t.Context())
}

// machine adds a running machine to the fake runtime, with annotations.
func (f *reclaimFixture) machine(id string, annotations map[string]string) {
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	f.rt.machines[id] = v1alpha2.MachineState_MACHINE_STATE_RUNNING
	f.rt.annotations["machine/"+id] = annotations
}

// snapshot adds a snapshot taken from machine to the fake runtime.
func (f *reclaimFixture) snapshot(id, machine string) {
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	f.rt.snapshots[id] = machine
}

func (f *reclaimFixture) deletePod(name string) {
	f.cluster.mu.Lock()
	defer f.cluster.mu.Unlock()
	delete(f.cluster.pods, "team-a/"+name)
}

// What the node agent made and nothing owns any more, the Machine of a
// record lost, the VM of a Pod the API server no longer has, a node-disk
// snapshot no record holds, the snapshot of a SandboxSnapshot gone and a
// template snapshot no record holds, is deleted only once it has gone
// unowned for the grace, each with an event on the Node; what a record,
// a Pod or a SandboxSnapshot still holds, and what the node agent did not
// name, stays.
func TestReclaimDeletesOnlyWhatNothingOwnsOnceTheGraceHasPassed(t *testing.T) {
	f := newReclaimFixture(t, templateStore{}, sandboxSnapshot("team-a", "kept", "ws-1", "uid-kept"))
	f.machine("lost", map[string]string{annotationSandboxID: "sb-lost"})
	f.machine("foreign", nil)
	f.snapshot("sb-lost-s0", "sb-lost-r2")
	f.snapshot("sb-1-s0", "sb-1")
	f.snapshot("sandbox-snapshot-uid-gone", "sb-1")
	f.snapshot("sandbox-snapshot-uid-kept", "sb-1")
	f.snapshot("template-0123456789abcdef", "template-0123456789abcdef")
	f.snapshot("foreign-snap", "foreign")
	f.shim.mu.Lock()
	f.shim.recs.Containers["sb-1"].StaleSnapshots = []snapshotRef{{ID: "sb-1-s0", Digest: fakeDigest("sb-1-s0")}}
	f.shim.mu.Unlock()
	f.deletePod("ws-2")
	reclaimed := []string{"sb-lost-s0", "sandbox-snapshot-uid-gone", "template-0123456789abcdef"}
	everything := append([]string{"sb-1-s0", "foreign-snap", "sandbox-snapshot-uid-kept"}, reclaimed...)

	f.passAt(t, 0)
	f.passAt(t, testGrace-time.Second)

	assert.ElementsMatch(t, everything, f.rt.heldSnapshots(), "nothing goes within the grace")
	for _, id := range []string{"lost", "foreign", "sb-1", "sb-2"} {
		assert.True(t, f.rt.exists(id), "machine %s within the grace", id)
	}
	assert.Contains(t, f.shim.recs.Containers, "sb-2")
	assert.Empty(t, f.events.recorded())

	f.passAt(t, testGrace)

	assert.ElementsMatch(t, []string{"sb-1-s0", "foreign-snap", "sandbox-snapshot-uid-kept"}, f.rt.heldSnapshots(),
		"the orphans go; a snapshot a record holds, one of a SandboxSnapshot still there and one the node agent did not name stay")
	assert.False(t, f.rt.exists("lost"), "a Machine of the node agent's that no record holds goes")
	assert.False(t, f.rt.exists("sb-2"), "the VM of a Pod the API server no longer has goes")
	assert.NotContains(t, f.shim.recs.Containers, "sb-2")
	assert.NotContains(t, f.shim.recs.Containers, "sb-2")
	assert.True(t, f.rt.exists("sb-1"), "the VM of a Pod still there stays")
	assert.True(t, f.rt.exists("foreign"), "a Machine the node agent did not name stays")
	assert.Contains(t, f.shim.recs.Containers, "sb-1")
	assert.Len(t, f.events.recorded(), 5)
	for _, e := range f.events.recorded() {
		assert.Contains(t, e, testNode+" "+ReasonReclaimed+": reclaimed ")
	}
	assert.Contains(t, f.events.recorded(), testNode+" "+ReasonReclaimed+": reclaimed the VM and snapshots of the deleted Pod of sandbox sb-2 from handler "+testHandler+", 1073741824 bytes, unowned for 10m0s")

	f.passAt(t, testGrace+time.Minute)
	assert.Len(t, f.events.recorded(), 5, "nothing is reclaimed twice")
}

// A Pod the API server holds again under another uid is another Pod, so the
// VM of the one recorded goes.
func TestReclaimTakesAPodOfAnotherUIDAsGone(t *testing.T) {
	f := newReclaimFixture(t, templateStore{})
	f.cluster.mu.Lock()
	f.cluster.pods["team-a/ws-2"] = podWithMemory("uid-2b", "1Gi")
	f.cluster.mu.Unlock()

	f.passAt(t, 0)
	f.passAt(t, testGrace)

	assert.False(t, f.rt.exists("sb-2"))
	assert.True(t, f.rt.exists("sb-1"), "the control: the Pod of the uid recorded keeps its VM")
}

// The VM of a Pod the reclaim takes leaves no entry in the sleep book, as a
// Delete leaves none: with no IdlePauser running, nothing else forgets it.
func TestReclaimLeavesNoSleepEntry(t *testing.T) {
	f := newReclaimFixture(t, templateStore{})
	f.shim.sleep.use("sb-1")()
	f.shim.sleep.use("sb-2")()
	f.deletePod("ws-2")

	f.passAt(t, 0)
	f.passAt(t, testGrace)

	require.False(t, f.rt.exists("sb-2"), "the setup: the VM of the deleted Pod is reclaimed")
	f.shim.sleep.mu.Lock()
	defer f.shim.sleep.mu.Unlock()
	assert.NotContains(t, f.shim.sleep.vms, "sb-2")
	assert.Contains(t, f.shim.sleep.vms, "sb-1", "the control: the VM of a Pod still there keeps its entry")
}

// An owner that comes back restarts the grace: what is unowned must be so
// for the whole grace, pass after pass.
func TestReclaimRestartsTheGraceWhenAnOwnerComesBack(t *testing.T) {
	f := newReclaimFixture(t, templateStore{})
	f.snapshot("sandbox-snapshot-uid-x", "sb-1")

	f.passAt(t, 0)
	f.snapshots.add(sandboxSnapshot("team-a", "x", "ws-1", "uid-x"))
	f.passAt(t, testGrace/2)
	f.snapshots.delete("team-a", "x")
	f.passAt(t, testGrace)

	assert.Contains(t, f.rt.heldSnapshots(), "sandbox-snapshot-uid-x", "unowned since the last pass only")

	f.passAt(t, testGrace*2-time.Second)
	assert.Contains(t, f.rt.heldSnapshots(), "sandbox-snapshot-uid-x")
	f.passAt(t, testGrace*2)
	assert.NotContains(t, f.rt.heldSnapshots(), "sandbox-snapshot-uid-x", "gone once unowned for the grace since it was found again")
}

// A template snapshot goes once its SandboxTemplate is gone, no longer
// annotated or of another generation, or no key names it since the node agent
// or its handler changed, and nothing waits to be restored from it; the
// snapshot of a template unchanged stays.
func TestReclaimDeletesAStaleTemplateSnapshotNothingWaitsOn(t *testing.T) {
	on := map[string]string{workspaceapi.AnnotationTemplateSnapshot: "true"}
	templates := templateStore{
		"team-a/same":    {Annotations: on, Generation: 1},
		"team-a/changed": {Annotations: on, Generation: 2},
		"team-a/off":     {Annotations: map[string]string{}, Generation: 1},
		"team-a/waited":  {Annotations: map[string]string{}, Generation: 1},
	}
	f := newReclaimFixture(t, templates)
	f.shim.mu.Lock()
	f.shim.recs.Templates = map[string]*templateSnapshot{}
	for _, name := range []string{"same", "changed", "off", "gone", "waited"} {
		id := "template-" + name
		f.snapshot(id, id)
		f.shim.recs.Templates[name] = &templateSnapshot{Template: "team-a/" + name, Handler: testHandler, Snapshot: snapshotRef{ID: id, Digest: fakeDigest(id)}, Generation: 1, Made: templatesMadeBy(nil)}
	}
	// Records of a node agent or a kernel of before, whose templates are
	// unchanged.
	for name, made := range map[string]string{"old": "", "kernel": templatesMadeBy(&v1alpha2.GetRuntimeInfoResponse{Kernels: []*v1alpha2.NodeKernel{{Digest: "sha256:before", IsDefault: true}}})} {
		id := "template-" + name
		f.snapshot(id, id)
		f.shim.recs.Templates[name] = &templateSnapshot{Template: "team-a/same", Handler: testHandler, Snapshot: snapshotRef{ID: id, Digest: fakeDigest(id)}, Generation: 1, Made: made}
	}
	f.shim.recs.Containers["sb-waits"] = &container{
		ID: "sb-waits", Kind: kindSandbox, SandboxID: "sb-waits", Handler: testHandler, MachineID: "sb-waits",
		Proc:         &process{Status: statusCreated},
		FromTemplate: &templateStart{Key: "waited", Snapshot: snapshotRef{ID: "template-waited", Digest: fakeDigest("template-waited")}},
	}
	f.shim.mu.Unlock()

	f.passAt(t, 0)
	f.passAt(t, testGrace)

	assert.ElementsMatch(t, []string{"template-same", "template-waited"}, f.rt.heldSnapshots())
	assert.ElementsMatch(t, []string{"same", "waited"}, keys(f.shim.recs.Templates))
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The disk usage is the bytes micad lists, by what holds them, and the
// reclaims are counted by what held what went.
func TestReclaimReportsTheDiskUsageByHolder(t *testing.T) {
	f := newReclaimFixture(t, templateStore{}, sandboxSnapshot("team-a", "kept", "ws-1", "uid-kept"))
	f.snapshot("sandbox-snapshot-uid-kept", "sb-1")
	f.snapshot("sb-lost-s0", "sb-lost")
	f.machine("foreign", nil)

	f.passAt(t, 0)
	usage, reclaimed := f.r.diskUsage()
	assert.Equal(t, map[string]int64{
		holderMachine: 2 * fakeRootDisk, holderSandboxSnapshot: fakeMemory, holderUnowned: fakeMemory, holderOther: fakeRootDisk,
	}, usage)
	assert.Empty(t, reclaimed)

	f.passAt(t, testGrace)
	sums := diskSums(t, f.shim)
	assert.Equal(t, map[string]int64{
		holderMachine: 2 * fakeRootDisk, holderNodeSnapshot: 0, holderSandboxSnapshot: fakeMemory, holderTemplate: 0, holderUnowned: fakeMemory, holderOther: fakeRootDisk,
	}, sums[DiskUsage], "the usage is the last pass's, before its reclaims, each holder reported")
	assert.Equal(t, map[string]int64{holderMachine: 0, holderNodeSnapshot: 1, holderSandboxSnapshot: 0, holderTemplate: 0}, sums[Reclaimed])
}

// diskSums collects DiskUsage and Reclaimed from shim's instruments, by
// holder.
func diskSums(t *testing.T, shim *Shim) map[string]map[string]int64 {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	require.NoError(t, shim.Instrument(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter(TelemetryScope)))
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			data, ok := m.Data.(metricdata.Sum[int64])
			if !ok || m.Name != DiskUsage && m.Name != Reclaimed {
				continue
			}
			out[m.Name] = map[string]int64{}
			for _, p := range data.DataPoints {
				holder, _ := p.Attributes.Value(DiskHolder)
				out[m.Name][holder.AsString()] = p.Value
			}
		}
	}
	return out
}

func TestNewReclaimerRefusesNoGrace(t *testing.T) {
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), newFakeRuntime(), newFakeRuntime().serve(t))
	_, err := NewReclaimer(shim, nil, nil, nil, nil, ReclaimOptions{}, testLog())
	assert.Error(t, err)
	_, err = NewReclaimer(shim, nil, nil, nil, nil, ReclaimOptions{Grace: time.Nanosecond}, testLog())
	assert.NoError(t, err, "the control: any grace above zero")
}

// heldBack is how long a shim call goes unanswered before it is taken as held
// back until micad answers. The call may wait for a write of the records to the
// disk, as when the VM's watch records the exit of the VM a reclaim stopped, so
// this is more than a slow host takes for one.
const heldBack = 30 * time.Second

// A reclaim whose call to micad is slow to be answered holds back no shim
// call: the VM of a deleted Pod, a Machine no record holds, the snapshot of
// a SandboxSnapshot gone and a stale template snapshot are each ended
// outside the records' lock.
func TestAReclaimHoldsNoShimCallBack(t *testing.T) {
	for _, tc := range []struct {
		name, held string
		snapshot   bool
	}{
		{name: "the VM of a deleted Pod", held: "sb-2"},
		{name: "a Machine no record holds", held: "lost"},
		{name: "the snapshot of a SandboxSnapshot gone", held: "sandbox-snapshot-uid-gone", snapshot: true},
		{name: "a stale template snapshot", held: "template-gone", snapshot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReclaimFixture(t, templateStore{})
			f.deletePod("ws-2")
			f.machine("lost", map[string]string{annotationSandboxID: "sb-lost"})
			f.snapshot("sandbox-snapshot-uid-gone", "sb-1")
			f.snapshot("template-gone", "template-gone")
			f.shim.mu.Lock()
			f.shim.recs.Templates = map[string]*templateSnapshot{"gone": {Template: "team-a/gone", Handler: testHandler, Snapshot: snapshotRef{ID: "template-gone", Digest: fakeDigest("template-gone")}}}
			f.shim.mu.Unlock()
			hook, held, release := holdCall(tc.held)
			if tc.snapshot {
				f.rt.set(func() { f.rt.onDeleteSnapshot = hook })
			} else {
				f.rt.set(func() { f.rt.onDelete = hook })
			}
			f.passAt(t, 0)

			passed := make(chan struct{})
			go func() {
				defer close(passed)
				f.passAt(t, testGrace)
			}()
			<-held
			answered := make(chan error, 1)
			go func() {
				_, err := f.shim.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "sb-1"})
				answered <- err
			}()
			select {
			case err := <-answered:
				assert.NoError(t, err, "a shim call is answered while the reclaim waits on micad")
			case <-time.After(heldBack):
				t.Error("a shim call waits on the reclaim's call to micad")
				close(release)
				<-answered
				<-passed
				return
			}
			close(release)
			<-passed
			assert.False(t, f.rt.exists("sb-2") || f.rt.exists("lost"), "the control: the held reclaim ends what it names")
			assert.NotContains(t, f.rt.heldSnapshots(), tc.held)
			assert.NotContains(t, f.shim.recs.Containers, "sb-2")
			assert.Empty(t, f.shim.recs.Templates)
		})
	}
}

package node

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// fakeSuspendAPI is fakeSandboxes with the podTemplate's node affinity terms
// and the events recorded.
type fakeSuspendAPI struct {
	*fakeSandboxes
	events    []string
	messages  []string
	warnings  []string
	podEvents []podEvent
	termsErr  error
	// sandboxErr, when set, answers every read of a Sandbox, as an API
	// server that times out does.
	sandboxErr error
}

func (f *fakeSuspendAPI) Sandbox(ctx context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	if f.sandboxErr != nil {
		return SandboxObject{}, f.sandboxErr
	}
	return f.fakeSandboxes.Sandbox(ctx, ref)
}

func (f *fakeSuspendAPI) SetNodeSelectorTerms(_ context.Context, ref nodeapi.Sandbox, rv string, terms []corev1.NodeSelectorTerm) (string, error) {
	if f.termsErr != nil {
		return "", f.termsErr
	}
	o, err := f.bump(ref, rv)
	if err != nil {
		return "", err
	}
	o.NodeSelectorTerms = terms
	return o.ResourceVersion, nil
}

func (f *fakeSuspendAPI) RecordSandboxEvent(_ context.Context, ref nodeapi.Sandbox, _, reason, message string, warning bool) error {
	f.events = append(f.events, ref.Name+" "+reason)
	f.messages = append(f.messages, reason+": "+message)
	if warning {
		f.warnings = append(f.warnings, ref.Name+" "+reason)
	}
	return nil
}

func (f *fakeSuspendAPI) RecordPodEvent(_ context.Context, _, name, _, reason, message string, warning bool) error {
	f.podEvents = append(f.podEvents, podEvent{name: name, reason: reason, message: message, warning: warning})
	return nil
}

type podEvent struct {
	name, reason, message string
	warning               bool
}

type suspendFixture struct {
	rt      *fakeRuntime
	shim    *Shim
	client  v1alpha1.ShimServiceClient
	api     *fakeSuspendAPI
	cluster *fakeCluster
	sp      *Suspender
}

// userTerm is a node affinity term the Sandbox's own podTemplate has.
var userTerm = corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "mica.garam.sh/node", Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}}}}

// newSuspendFixture runs Pod team-a/ws-1 as pod-1 and ctr-1, its Sandbox
// Running with a node affinity term of its own.
func newSuspendFixture(t *testing.T) *suspendFixture {
	t.Helper()
	return suspendFixtureOf(t, newFakeRuntime(), podWithMemory("uid-1", "1Gi"), func(*Shim) {})
}

// suspendFixtureOf is newSuspendFixture with Pod team-a/ws-1 as pod, on a Shim
// configure has set up.
func suspendFixtureOf(t *testing.T, rt *fakeRuntime, pod *Pod, configure func(*Shim)) *suspendFixture {
	t.Helper()
	path, shim := serveShim(t, t.TempDir()+"/state.json", rt, rt.serve(t))
	configure(shim)
	f := &suspendFixture{rt: rt, shim: shim, client: shimClient(t, path), api: &fakeSuspendAPI{fakeSandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		ws1: {UID: "sb-uid", ResourceVersion: "1", Annotations: map[string]string{}, OperatingMode: "Running", NodeSelectorTerms: []corev1.NodeSelectorTerm{userTerm}, TemplateDigest: madeFrom},
	}}}}
	f.cluster = newFakeCluster(map[string]*Pod{"team-a/ws-1": pod})
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, f.cluster))
	f.sp = NewSuspender(shim, f.api, f.cluster, testNode, 0, 0, testLog())
	startPod(t, f.client, "pod-1", "ctr-1")
	return f
}

func (f *suspendFixture) sandbox() *SandboxObject { return f.api.objects[ws1] }

// madeFrom is the digest of the fixture's Sandbox's podTemplate as its first
// VM is made.
const madeFrom = "v1:made"

// endPod kills the container as the kubelet does when its Sandbox is
// Suspended, answering Kill's error, and, when it stopped, deletes the
// container and the sandbox.
func (f *suspendFixture) endPod(t *testing.T, sandbox, id string) error {
	t.Helper()
	if _, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: id, Signal: 15}); err != nil {
		return err
	}
	waitFor(t, f.client, id, "")
	_, err := f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: id})
	require.NoError(t, err)
	_, err = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: sandbox, Signal: 9})
	require.NoError(t, err)
	waitFor(t, f.client, sandbox, "")
	_, err = f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: sandbox})
	require.NoError(t, err)
	return nil
}

func callsWith(rt *fakeRuntime, prefix string) []string {
	return slices.DeleteFunc(rt.callsMade(), func(c string) bool { return !strings.HasPrefix(c, prefix) })
}

func indexOf(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

// Suspended to Running and back: the VM is written to a snapshot before its
// Pod ends, the Sandbox names it and is pinned to the node, the next Pod's VM
// is restored from it, and then the annotation, the pin and the snapshot go.
func TestASuspendedSandboxsVMIsRestoredIntoItsNextPod(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended

	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))

	calls := f.rt.callsMade()
	snap, stop := indexOf(calls, "SnapshotMachine pod-1 suspend-pod-1"), indexOf(calls, "StopMachine pod-1")
	require.GreaterOrEqual(t, snap, 0, "the VM is snapshotted: %v", calls)
	assert.Less(t, snap, stop, "before it is stopped: %v", calls)
	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	assert.Equal(t, workspaceapi.SuspendSnapshot{Node: testNode, Handler: testHandler, SnapshotID: "suspend-pod-1", Digest: fakeDigest("suspend-pod-1"), ImageDigest: testDigest, Images: map[string]string{"ws": testDigest}, TemplateDigest: madeFrom}, named)
	require.Len(t, f.sandbox().NodeSelectorTerms, 1)
	pinned := f.sandbox().NodeSelectorTerms[0]
	assert.Equal(t, userTerm.MatchExpressions, pinned.MatchExpressions, "the Sandbox's own term still applies")
	assert.Equal(t, []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{testNode}}}, pinned.MatchFields, "and the next Pod is pinned to the node")
	assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendSnapshotTaken)
	f.sp.pass(t.Context())
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the snapshot outlives the Pod")

	f.sandbox().OperatingMode = "Running"
	startPod(t, f.client, "pod-2", "ctr-2")
	restore := f.rt.restores["pod-2"]
	require.NotNil(t, restore, "the next Pod's VM is restored")
	assert.Equal(t, "suspend-pod-1", restore.GetSnapshotId())
	assert.Empty(t, restore.GetHostname(), "the same computer, which keeps its identity")
	assert.NotContains(t, f.rt.created, "pod-2", "and not booted")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-2"))

	f.sp.pass(t.Context())
	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot, "the annotation goes once restored")
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms, "and the pin, the Sandbox's own term kept")
	assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendSnapshotRestored)
	_, err = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-2", Signal: 9})
	require.NoError(t, err)
	waitFor(t, f.client, "ctr-2", "")
	_, err = f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)
	_, err = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-2", Signal: 9})
	require.NoError(t, err)
	waitFor(t, f.client, "pod-2", "")
	_, err = f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-2"})
	require.NoError(t, err)
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "and the snapshot with the restored VM")
}

// A snapshot that fails leaves the VM running and the Pod not ended, with a
// warning event, and a later Kill that succeeds ends it.
func TestASuspendedSandboxsPodDoesNotEndWhenItsSnapshotFails(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })

	err := f.endPod(t, "pod-1", "ctr-1")
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "disk full")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"), "the VM runs on")
	assert.Empty(t, callsWith(f.rt, "StopMachine"))
	st, err := f.client.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms, "nor pinned")
	assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendSnapshotFailed)

	f.rt.set(func() { f.rt.snapshotErr = nil })
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"), "the kubelet's next Kill keeps it and ends the Pod")
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

// A pin that cannot be written leaves the Pod running too: its next Pod could
// otherwise land where the snapshot is not. The snapshot already taken is
// taken off the Sandbox and deleted, since the VM runs on, and the kubelet's
// next Kill writes the VM again rather than keeping the snapshot micad holds
// under the same id.
func TestASuspendedSandboxsPodDoesNotEndUnpinned(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.api.termsErr = errors.New("forbidden")

	require.Error(t, f.endPod(t, "pod-1", "ctr-1"))
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"))
	assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendSnapshotFailed)
	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot, "the annotation written before the pin failed is taken off")
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "and the snapshot, older than the VM from now on, deleted")
	assert.Empty(t, f.shim.recs.Suspended)

	f.api.termsErr = nil
	before := len(f.rt.callsMade())
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	retry := f.rt.callsMade()[before:]
	assert.Equal(t, []string{"SnapshotMachine pod-1 suspend-pod-1"}, slices.DeleteFunc(slices.Clone(retry), func(c string) bool { return !strings.HasPrefix(c, "SnapshotMachine") }), "the next Kill writes the VM again")
	assert.Less(t, indexOf(retry, "SnapshotMachine"), indexOf(retry, "StopMachine pod-1"), "%v", retry)
	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	assert.Equal(t, "suspend-pod-1", named.SnapshotID)
}

// A snapshot micad holds under the id a Kill writes the VM to, which no
// finished suspend names, is older than the VM: the Kill deletes it and
// writes the VM again instead of taking micad's conflict as its own snapshot.
func TestASuspendDoesNotKeepAnOlderSnapshotOfTheSameID(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	_, err := f.rt.SnapshotMachine(t.Context(), &v1alpha2.SnapshotMachineRequest{SnapshotId: "suspend-pod-1", MachineId: "pod-1"})
	require.NoError(t, err)
	before := len(f.rt.callsMade())

	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	calls := f.rt.callsMade()[before:]
	del, snap := indexOf(calls, "DeleteSnapshot suspend-pod-1"), indexOf(calls, "SnapshotMachine pod-1 suspend-pod-1")
	require.GreaterOrEqual(t, del, 0, "the older snapshot is deleted: %v", calls)
	assert.Less(t, del, snap, "before the VM is written again: %v", calls)
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

// A snapshot whose VM ran on, not ended by its Kill, is older than the VM. Once
// the Sandbox is no longer Suspended no later Pod is restored from it: the
// VM's Kill, or else a pass, takes it off the Sandbox, puts the Sandbox's own
// terms back and deletes it, and the next Pod boots.
func TestAStaleSuspendSnapshotIsNotRestoredIntoALaterPod(t *testing.T) {
	// stale leaves ctr-1's VM snapshotted, annotated and pinned but running, as
	// a Kill refused after its suspend leaves it, and the Sandbox Running.
	stale := func(t *testing.T) *suspendFixture {
		f := newSuspendFixture(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		release, err := f.shim.suspendFirst(t.Context(), "pod-1")
		require.NoError(t, err)
		release()
		require.Contains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
		f.sandbox().OperatingMode = "Running"
		return f
	}
	gone := func(t *testing.T, f *suspendFixture) {
		t.Helper()
		assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
		assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms)
		assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
		assert.Empty(t, f.shim.recs.Suspended)
	}

	t.Run("its VM's kill", func(t *testing.T) {
		f := stale(t)
		require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
		gone(t, f)
		startPod(t, f.client, "pod-2", "ctr-2")
		assert.Nil(t, f.rt.restores["pod-2"], "the next Pod is not restored from it")
		assert.Contains(t, f.rt.created, "pod-2", "but booted")
	})
	t.Run("a pass", func(t *testing.T) {
		f := stale(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		f.sp.pass(t.Context())
		require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the control: kept while the Sandbox is Suspended")
		f.sandbox().OperatingMode = "Running"
		f.sp.pass(t.Context())
		require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "and within the keep grace, though the Sandbox reads Running")
		f.sp.now = func() time.Time { return time.Now().Add(DefaultSuspendKeepGrace) }
		f.sp.pass(t.Context())
		gone(t, f)
	})
	t.Run("a restore", func(t *testing.T) {
		f := stale(t)
		_, _, err := f.sp.toRestore(t.Context(), ws1, "uid-1", testHandler, nil, nil, nil)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "older than its VM")
	})
}

// A VM that ran on after its snapshot was named on the Sandbox outdates it, also
// once it ended while the snapshot could not be taken off: no Pod is restored
// from it, and the next boots once a pass took it off.
func TestASnapshotWhoseVMRanOnIsNotRestoredOnceTheVMEnded(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	from, _, err := f.sp.toRestore(t.Context(), ws1, "uid-2", testHandler, nil, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, from, "the control: one whose VM did not run on")

	f.shim.outdated(ws1, *f.shim.suspendRecord(ws1))
	_, _, err = f.sp.toRestore(t.Context(), ws1, "uid-2", testHandler, nil, nil, nil)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))

	f.sp.pass(t.Context())
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "though its Sandbox is Suspended and within the grace")
	from, discarded, err := f.sp.toRestore(t.Context(), ws1, "uid-2", testHandler, nil, nil, nil)
	require.NoError(t, err)
	assert.Nil(t, from)
	assert.True(t, discarded, "and it is not restored from an older SandboxSnapshot")
}

// A suspend snapshot is recorded before it is taken, so one a restart cut
// short, never annotated and its digest never answered, is still found and
// deleted.
func TestASuspendSnapshotCutShortByARestartIsDeleted(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	var recorded *suspendSnapshot
	f.rt.set(func() { f.rt.onSnapshot = func(string) { recorded = f.shim.suspendRecord(ws1) } })
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	require.NotNil(t, recorded, "the record is written before the snapshot")
	assert.Equal(t, snapshotRef{ID: "suspend-pod-1"}, recorded.Snapshot)

	// What a node agent that restarted at the snapshot finds.
	f2 := newSuspendFixture(t)
	f2.rt.set(func() { f2.rt.onSnapshot = nil })
	_, err := f2.rt.SnapshotMachine(t.Context(), &v1alpha2.SnapshotMachineRequest{SnapshotId: "suspend-pod-1", MachineId: "pod-1"})
	require.NoError(t, err)
	require.NoError(t, f2.shim.putSuspend(ws1, recorded))
	f2.sp.pass(t.Context())
	assert.NotContains(t, f2.rt.heldSnapshots(), "suspend-pod-1")
	assert.Empty(t, f2.shim.recs.Suspended)
}

// Every signal Kill delivers to a container's own process stops its VM, so a
// SIGINT, an image's stop signal, is preceded by the snapshot as SIGTERM is.
func TestASuspendedSandboxsVMIsSnapshottedWhateverSignalStopsIt(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 2})
	require.NoError(t, err)
	waitFor(t, f.client, "ctr-1", "")
	calls := f.rt.callsMade()
	snap, stop := indexOf(calls, "SnapshotMachine pod-1 suspend-pod-1"), indexOf(calls, "SignalExec entrypoint")
	require.GreaterOrEqual(t, snap, 0, "%v", calls)
	assert.Less(t, snap, stop, "%v", calls)
}

// The kubelet's TERM and KILL of one container take one snapshot: a second
// Kill waits until the first has signalled the VM, and then finds the VM
// signalled and its snapshot kept, rather than writing the VM again while it
// stops.
func TestTwoKillsOfASuspendedPodTakeOneSnapshot(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	// The first Kill's suspend, its signal not delivered yet.
	release, err := f.shim.suspendFirst(t.Context(), "pod-1")
	require.NoError(t, err)
	second := make(chan error, 1)
	go func() {
		_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
		second <- err
	}()
	select {
	case err := <-second:
		t.Fatalf("the second Kill ran before the first signalled the VM: %v, %v", err, f.rt.callsMade())
	case <-time.After(200 * time.Millisecond):
	}
	// The first Kill signals the VM and lets the second go.
	f.shim.mu.Lock()
	f.shim.recs.Containers["ctr-1"].Proc.Signalled = 15
	f.shim.mu.Unlock()
	release()
	require.NoError(t, <-second)
	waitFor(t, f.client, "ctr-1", "")
	assert.Len(t, callsWith(f.rt, "SnapshotMachine"), 1, "%v", f.rt.callsMade())
	assert.Empty(t, callsWith(f.rt, "DeleteSnapshot"))
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	assert.True(t, namesSnapshot(*f.sandbox(), "suspend-pod-1"))
}

// A VM with much to write out holds its own Kill alone: another Pod ends, and
// a pass goes by, meanwhile.
func TestALongSuspendHoldsUpNoOtherPod(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	ws2 := nodeapi.Sandbox{Namespace: "team-a", Name: "ws-2"}
	f.api.objects[ws2] = &SandboxObject{UID: "sb-2", ResourceVersion: "1", Annotations: map[string]string{}, OperatingMode: "Running"}
	require.NoError(t, f.shim.putSuspend(ws1, &suspendSnapshot{Handler: testHandler, Snapshot: snapshotRef{ID: "suspend-pod-1"}, ContainerID: "pod-1"}))
	release := f.sp.turn(ws1) // the Kill of ws-1, writing its VM out

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.sp.pass(context.Background())
		f.sp.turn(ws2)()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("another Sandbox waits for the suspend of this one")
	}
	assert.NotNil(t, f.shim.suspendRecord(ws1), "the pass left the Sandbox in its Kill's hands")
	release()
	f.sp.pass(t.Context())
	assert.Nil(t, f.shim.suspendRecord(ws1), "the control: a pass takes an unfinished suspend off")
	assert.Empty(t, f.sp.turns)
}

// A Pod that asks for a device, which has no snapshot, ends without its
// memory, with a warning event.
func TestASuspendedPodWithADeviceEndsWithoutItsMemory(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	pod := f.cluster.pods["team-a/ws-1"]
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"example.com/fpga": resource.MustParse("1")}

	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	assert.Empty(t, callsWith(f.rt, "SnapshotMachine"))
	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
	assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendMemoryNotKept)
}

// A Sandbox that is Running, or being deleted, ends its Pod with no snapshot.
func TestAPodEndsWithNoSnapshotUnlessItsSandboxIsSuspended(t *testing.T) {
	for name, set := range map[string]func(*SandboxObject){
		"running":  func(*SandboxObject) {},
		"deleting": func(o *SandboxObject) { o.OperatingMode, o.Deleting = workspaceapi.OperatingModeSuspended, true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSuspendFixture(t)
			set(f.sandbox())
			require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
			assert.Empty(t, callsWith(f.rt, "SnapshotMachine"))
			assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
		})
	}
}

// A Pod whose Sandbox names a suspend snapshot that does not match it boots
// cold, a Warning Event on the Pod names the mismatch, the annotation is left
// to the Sandbox's owner, and the snapshot the node holds is deleted.
func TestAPodBootsColdWhenItsSuspendSnapshotDoesNotMatch(t *testing.T) {
	held := workspaceapi.SuspendSnapshot{Node: testNode, Handler: testHandler, SnapshotID: "suspend-x", Digest: "sha256:x"}
	for name, tc := range map[string]struct {
		value, want string
	}{
		"of another node":    {value: workspaceapi.SuspendSnapshot{Node: "node-2", Handler: testHandler, SnapshotID: "suspend-x", Digest: "sha256:x"}.String(), want: "node-2"},
		"of another handler": {value: workspaceapi.SuspendSnapshot{Node: testNode, Handler: "mica-computer", SnapshotID: "suspend-x", Digest: "sha256:x"}.String(), want: "mica-computer"},
		"of another image":   {value: workspaceapi.SuspendSnapshot{Node: testNode, Handler: testHandler, SnapshotID: "suspend-x", Digest: "sha256:x", ImageDigest: "sha256:other"}.String(), want: "sha256:other"},
		"not parsed":         {value: "not json", want: workspaceapi.AnnotationSuspendSnapshot},
		"not held":           {value: held.String(), want: "holds no suspend snapshot suspend-x"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSuspendFixture(t)
			f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot] = tc.value
			startPod(t, f.client, "pod-2", "ctr-2")
			assert.Contains(t, f.rt.created, "pod-2", "booted")
			assert.Nil(t, f.rt.restores["pod-2"])
			require.Len(t, f.api.podEvents, 1)
			ev := f.api.podEvents[0]
			assert.Equal(t, ReasonSuspendSnapshotDiscarded, ev.reason)
			assert.True(t, ev.warning)
			assert.Contains(t, ev.message, tc.want)
			assert.Equal(t, tc.value, f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot], "the annotation is the Sandbox owner's")
		})
	}
	t.Run("the control: none named boots", func(t *testing.T) {
		f := newSuspendFixture(t)
		startPod(t, f.client, "pod-2", "ctr-2")
		assert.Contains(t, f.rt.created, "pod-2")
		assert.Empty(t, f.api.podEvents)
	})
}

// A suspend snapshot the node took, of images the next Pod does not have, is
// deleted with its record and its pin as the Pod boots; the annotation stays.
func TestASuspendSnapshotOfOtherImagesIsDeletedAsThePodBoots(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	named.ImageDigest, named.Images = "sha256:other", map[string]string{"ws": "sha256:other"}
	f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot] = named.String()
	f.sandbox().OperatingMode = "Running"

	startPod(t, f.client, "pod-2", "ctr-2")

	assert.Contains(t, f.rt.created, "pod-2", "booted")
	assert.Nil(t, f.rt.restores["pod-2"])
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	assert.Empty(t, f.shim.recs.Suspended)
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms, "the pin is off")
	assert.Equal(t, named.String(), f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.Len(t, f.api.podEvents, 1)
	assert.Equal(t, ReasonSuspendSnapshotDiscarded, f.api.podEvents[0].reason)
	assert.Contains(t, f.api.podEvents[0].message, "sha256:other")
}

// A suspend snapshot whose Sandbox was deleted is deleted.
func TestASuspendSnapshotGoesWithItsSandbox(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	f.sp.pass(t.Context())
	require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the control: held while its Sandbox names it")

	delete(f.api.objects, ws1)
	f.sp.pass(t.Context())
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	assert.Empty(t, f.shim.recs.Suspended)
}

// A Sandbox whose own term requires a node's name has it back once restored:
// the pin replaced it, and taking the pin off puts back the terms recorded
// before it.
func TestTakingThePinOffPutsBackTheSandboxsOwnNodeNameTerm(t *testing.T) {
	f := newSuspendFixture(t)
	own := []corev1.NodeSelectorTerm{
		{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{testNode}}}},
		{MatchExpressions: userTerm.MatchExpressions, MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-2", testNode}}}},
	}
	f.sandbox().NodeSelectorTerms = own
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	assert.Equal(t, suspendpin.PinTerms(own, testNode), f.sandbox().NodeSelectorTerms, "pinned")

	f.sandbox().OperatingMode = "Running"
	startPod(t, f.client, "pod-2", "ctr-2")
	require.NotNil(t, f.rt.restores["pod-2"])
	f.sp.pass(t.Context())
	assert.Equal(t, own, f.sandbox().NodeSelectorTerms)
}

// The kubelet's Kill ends at its deadline, but micad finishes the snapshot it
// was asked for all the same. The take, its record and the annotation run to
// their end on a bound of their own, so the VM is kept and its Pod ends,
// rather than leaving a snapshot no record names a digest of.
func TestASuspendOutlivesTheKillsDeadline(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.rt.set(func() { f.rt.onSnapshot = func(string) { time.Sleep(300 * time.Millisecond) } })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_, err := f.client.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.Equal(t, codes.DeadlineExceeded, status.Code(err), "the setup: the kubelet stops waiting during the snapshot: %v", err)
	f.sp.turn(ws1)() // the Kill's until it signalled the VM
	f.rt.set(func() { f.rt.onSnapshot = nil })

	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err, "the Sandbox names the snapshot")
	assert.Equal(t, fakeDigest("suspend-pod-1"), named.Digest)
	rec := f.shim.suspendRecord(ws1)
	require.NotNil(t, rec)
	assert.True(t, rec.Annotated)
	assert.Equal(t, fakeDigest("suspend-pod-1"), rec.Snapshot.Digest)
	waitFor(t, f.client, "ctr-1", "")
	assert.NotEmpty(t, callsWith(f.rt, "SignalExec entrypoint"), "and the VM's container was signalled")

	before := len(f.rt.callsMade())
	_, err = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
	require.NoError(t, err, "the kubelet's next Kill ends the Pod")
	assert.Empty(t, slices.DeleteFunc(f.rt.callsMade()[before:], func(c string) bool {
		return !strings.HasPrefix(c, "SnapshotMachine") && !strings.HasPrefix(c, "DeleteSnapshot")
	}), "without writing the VM again")
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

// A snapshot micad finished under the id after an earlier take stopped waiting
// for it lands between the Kill's look at micad's list and its snapshot, which
// micad answers as taken under another request ID. The Kill deletes it and
// writes the VM again instead of failing on it.
func TestASuspendReplacesASnapshotAnEarlierTakeLeftUnderItsID(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	landed := false
	f.rt.set(func() {
		f.rt.onSnapshot = func(id string) {
			if !landed {
				landed = true
				f.rt.snapshots[id] = "pod-1" // f.rt.mu is held
			}
		}
	})

	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	require.True(t, landed, "the setup: the leftover landed at the first snapshot")
	calls := callsWith(f.rt, "")
	assert.Len(t, callsWith(f.rt, "SnapshotMachine pod-1 suspend-pod-1"), 2, "%v", calls)
	assert.GreaterOrEqual(t, indexOf(calls, "DeleteSnapshot suspend-pod-1"), 0, "the leftover is deleted: %v", calls)
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	assert.Equal(t, fakeDigest("suspend-pod-1"), named.Digest)
	assert.NotContains(t, f.api.events, "ws-1 "+ReasonSuspendSnapshotFailed)
}

// A suspend that keeps failing refuses the Kill while retries are possible,
// and its Pod ends without its memory, with a Warning event, once it has
// failed maxSuspendAttempts times: the Pod is not kept Terminating for good.
func TestASuspendThatKeepsFailingEndsThePodAfterItsAttempts(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(f *suspendFixture)
	}{
		{"its snapshot fails", func(f *suspendFixture) {
			f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })
		}},
		{"the API server times out", func(f *suspendFixture) { f.api.sandboxErr = context.DeadlineExceeded }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuspendFixture(t)
			f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
			tc.fail(f)

			for attempt := 1; attempt < maxSuspendAttempts; attempt++ {
				err := f.endPod(t, "pod-1", "ctr-1")
				require.Equal(t, codes.Unavailable, status.Code(err), "attempt %d is refused while retries are possible: %v", attempt, err)
				assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"))
			}
			assert.NotContains(t, f.api.events, "ws-1 "+ReasonSuspendMemoryNotKept)

			require.NoError(t, f.endPod(t, "pod-1", "ctr-1"), "the last attempt ends the Pod")
			assert.Contains(t, f.api.warnings, "ws-1 "+ReasonSuspendMemoryNotKept, "with a Warning event")
			assert.Len(t, slices.DeleteFunc(slices.Clone(f.api.events), func(e string) bool { return e != "ws-1 "+ReasonSuspendMemoryNotKept }), 1,
				"and the sandbox's Kill after it does not try again: %v", f.api.events)
			assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot, "and nothing for its next Pod to restore")
			assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
		})
	}
}

// micad's refusal of a snapshot for want of memory leaves the VM running only
// while the suspend's bound allows (ADR 0202): then the Pod ends without its
// memory, and the event says why.
func TestARefusedSuspendLeavesTheVMRunningUntilTheBoundThenSaysWhy(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	const refusal = "not enough memory to write a snapshot"
	f.rt.set(func() {
		f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, refusal)
	})

	for attempt := 1; attempt < maxSuspendAttempts; attempt++ {
		err := f.endPod(t, "pod-1", "ctr-1")
		require.Equal(t, codes.Unavailable, status.Code(err), "attempt %d: %v", attempt, err)
		assert.Contains(t, err.Error(), refusal)
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"), "the VM runs on")
	}
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"), "at the bound the Pod ends")

	last := f.api.messages[len(f.api.messages)-1]
	assert.True(t, strings.HasPrefix(last, ReasonSuspendMemoryNotKept+": "), last)
	assert.Contains(t, last, refusal)
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

// A suspend that failed is retried within the Pod's termination grace period
// counted from its first failure, and past it the Pod ends without its
// memory.
func TestASuspendThatFailsPastThePodsGraceEndsThePod(t *testing.T) {
	grace := int64(120)
	for _, tc := range []struct {
		name  string
		grace *int64
		after time.Duration
		ends  bool
	}{
		{"the default grace passed", nil, 31 * time.Second, true},
		{"within the Pod's own grace", &grace, 31 * time.Second, false},
		{"the Pod's own grace passed", &grace, 121 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuspendFixture(t)
			f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
			f.cluster.pods["team-a/ws-1"].Spec.TerminationGracePeriodSeconds = tc.grace
			f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })
			start := time.Now()
			f.sp.now = func() time.Time { return start }
			require.Error(t, f.endPod(t, "pod-1", "ctr-1"), "the first failure is refused")

			f.sp.now = func() time.Time { return start.Add(tc.after) }
			err := f.endPod(t, "pod-1", "ctr-1")
			if tc.ends {
				require.NoError(t, err)
				assert.Contains(t, f.api.events, "ws-1 "+ReasonSuspendMemoryNotKept)
			} else {
				require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
				assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"))
			}
		})
	}
}

// A record written before its snapshot was answered names no digest. While
// micad still writes that snapshot, unlisted, a pass keeps the record rather
// than taking the snapshot for gone, and deletes it once it is written.
func TestAPassKeepsTheRecordOfASnapshotMicadIsStillWriting(t *testing.T) {
	f := newSuspendFixture(t)
	f.rt.mu.Lock()
	f.rt.snapshotting = "suspend-pod-1"
	f.rt.mu.Unlock()
	require.NoError(t, f.shim.putSuspend(ws1, &suspendSnapshot{Handler: testHandler, Snapshot: snapshotRef{ID: "suspend-pod-1"}, ContainerID: "pod-1", SandboxUID: "sb-uid"}))
	require.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the setup: micad does not list it yet")

	f.sp.pass(t.Context())
	assert.NotNil(t, f.shim.suspendRecord(ws1), "the record stays while micad writes the snapshot")

	f.rt.mu.Lock()
	f.rt.snapshotting = ""
	f.rt.snapshots["suspend-pod-1"] = "pod-1"
	f.rt.mu.Unlock()
	f.sp.pass(t.Context())
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "and the snapshot goes once written")
	assert.Nil(t, f.shim.suspendRecord(ws1))
}

// Once a suspend gave up, the VM's later Kills, such as the sandbox's, take
// no snapshot though one would now succeed, so nothing names the VM's
// half-stopped memory: the annotation the Sandbox's owner set is left as it
// is, and the next Pod boots cold.
func TestAfterASuspendGivesUpTheNextPodBootsCold(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	owners := workspaceapi.SuspendSnapshot{Node: "node-b", Handler: testHandler, SnapshotID: "suspend-old", Digest: fakeDigest("suspend-old")}.String()
	f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot] = owners
	f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })
	kill := func(id string, signal uint32) error {
		_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: id, Signal: signal})
		return err
	}
	for attempt := 1; attempt < maxSuspendAttempts; attempt++ {
		require.Error(t, kill("ctr-1", 15))
	}
	require.NoError(t, kill("ctr-1", 15), "the last attempt gives up")
	require.Contains(t, f.api.warnings, "ws-1 "+ReasonSuspendMemoryNotKept, "the setup: the suspend gave up")
	waitFor(t, f.client, "ctr-1", "")
	_, err := f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)

	f.rt.set(func() { f.rt.snapshotErr = nil })
	before := len(callsWith(f.rt, "SnapshotMachine"))
	require.NoError(t, kill("pod-1", 9))
	waitFor(t, f.client, "pod-1", "")
	_, err = f.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	assert.Len(t, callsWith(f.rt, "SnapshotMachine"), before, "the sandbox's Kill takes no snapshot")
	assert.Equal(t, owners, f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot], "the owner's annotation is left as it is")
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms, "and the Sandbox is not pinned")

	startPod(t, f.client, "pod-2", "ctr-2")
	assert.Nil(t, f.rt.restores["pod-2"], "the next Pod is not restored")
	assert.Contains(t, f.rt.created, "pod-2", "but boots cold")
}

// A suspend that just finished is kept by a pass while the Sandbox read does
// not yet name it, as when its owner has not recorded it or the read lags,
// and while the Sandbox cannot be read. Once the keep grace has passed, a
// Sandbox that still names no snapshot deletes it; one that names another
// snapshot deletes it at once.
func TestAPassKeepsAJustFinishedSuspendUntilTheSandboxShowsALaterState(t *testing.T) {
	finished := func(t *testing.T) *suspendFixture {
		f := newSuspendFixture(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
		require.Contains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot, "the setup: the suspend finished")
		delete(f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
		f.sandbox().OperatingMode = "Running"
		return f
	}
	t.Run("no annotation yet", func(t *testing.T) {
		f := finished(t)
		f.sp.pass(t.Context())
		assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "kept within the grace")
		assert.NotNil(t, f.shim.suspendRecord(ws1))

		f.sp.now = func() time.Time { return time.Now().Add(DefaultSuspendKeepGrace) }
		f.api.sandboxErr = context.DeadlineExceeded
		f.sp.pass(t.Context())
		assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "and past it while the Sandbox cannot be read")

		f.api.sandboxErr = nil
		f.sp.pass(t.Context())
		assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "deleted past it once the Sandbox still names none")
		assert.Nil(t, f.shim.suspendRecord(ws1))
	})
	t.Run("no annotation, the Sandbox still Suspended", func(t *testing.T) {
		f := finished(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		f.sp.pass(t.Context())
		require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the setup: kept within the grace")

		f.sp.now = func() time.Time { return time.Now().Add(DefaultSuspendKeepGrace) }
		f.sp.pass(t.Context())
		assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "deleted past it")
		assert.Nil(t, f.shim.suspendRecord(ws1))
	})
	t.Run("another snapshot named", func(t *testing.T) {
		f := finished(t)
		f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot] = workspaceapi.SuspendSnapshot{Node: testNode, Handler: testHandler, SnapshotID: "suspend-later", Digest: fakeDigest("suspend-later")}.String()
		f.sp.pass(t.Context())
		assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "deleted within the grace")
	})
}

// A suspend cut off before the annotation named its snapshot kept no memory
// the next Pod can have, so the pass that discards its record has that Pod
// boot cold, as a suspend that gave up does, and not from the SandboxSnapshot
// the Sandbox was created from, which is older.
func TestASuspendCutOffBeforeItNamedItsSnapshotBootsTheNextPodCold(t *testing.T) {
	cutOff := func(t *testing.T, annotated, passed bool) *suspendFixture {
		f := newSuspendFixture(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
		if !annotated {
			// What a node agent that stopped after the snapshot finds.
			rec := f.shim.suspendRecord(ws1)
			rec.Annotated = false
			require.NoError(t, f.shim.putSuspend(ws1, rec))
			delete(f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
		}
		if passed {
			f.sp.pass(t.Context())
		}
		f.sandbox().OperatingMode = "Running"
		f.shim.restores = restoresFrom{ID: "older"}
		startPod(t, f.client, "pod-2", "ctr-2")
		return f
	}
	f := cutOff(t, false, true)
	require.Empty(t, f.shim.recs.Suspended, "the setup: the pass discarded the record")
	assert.Nil(t, f.rt.restores["pod-2"], "nothing older is restored")
	assert.Contains(t, f.rt.created, "pod-2", "it boots cold")

	t.Run("a Pod made before the first pass", func(t *testing.T) {
		f := cutOff(t, false, false)
		assert.Nil(t, f.rt.restores["pod-2"], "nothing older is restored")
		assert.Contains(t, f.rt.created, "pod-2", "it boots cold")
	})

	t.Run("the control: a finished suspend is restored", func(t *testing.T) {
		f := cutOff(t, true, true)
		require.NotNil(t, f.rt.restores["pod-2"])
		assert.Equal(t, "suspend-pod-1", f.rt.restores["pod-2"].GetSnapshotId())
	})
}

// The annotation carries the digest of the podTemplate the VM was made from,
// not of the one the Sandbox holds as it is suspended, so that a change made
// while the VM ran is one the controller sees (ADR 0225).
func TestTheSuspendAnnotationCarriesTheDigestOfTheTemplateTheVMWasMadeFrom(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().TemplateDigest = "v1:changed"
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended

	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))

	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	assert.Equal(t, madeFrom, named.TemplateDigest)
}

// release does what mica-controller does to a Sandbox whose podTemplate no
// longer declares what its suspend snapshot's VM was made from.
func (f *suspendFixture) release() {
	o := f.sandbox()
	var original []corev1.NodeSelectorTerm
	if named, err := workspaceapi.ParseSuspendSnapshot(o.Annotations[workspaceapi.AnnotationSuspendSnapshot]); err == nil && named.TermsBeforePin != nil {
		if err := json.Unmarshal(named.TermsBeforePin, &original); err != nil {
			panic(err)
		}
	}
	delete(o.Annotations, workspaceapi.AnnotationSuspendSnapshot)
	o.Annotations[workspaceapi.AnnotationSuspendReleased] = workspaceapi.SuspendReleased{Node: testNode, SnapshotID: "suspend-pod-1"}.String()
	o.NodeSelectorTerms = suspendpin.Restore(o.NodeSelectorTerms, original, testNode)
}

// A Pod of a Sandbox the controller released boots cold and not from the
// SandboxSnapshot the Sandbox was created from, which is older, and the pass
// reclaims the snapshot the node holds.
func TestAReleasedSandboxBootsColdAndItsSnapshotIsReclaimed(t *testing.T) {
	suspended := func(t *testing.T) *suspendFixture {
		f := newSuspendFixture(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
		require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the setup: the node holds the memory")
		return f
	}
	t.Run("a Pod on the node", func(t *testing.T) {
		f := suspended(t)
		f.release()
		f.sandbox().OperatingMode = "Running"
		f.shim.restores = restoresFrom{ID: "older"}
		startPod(t, f.client, "pod-2", "ctr-2")

		assert.Nil(t, f.rt.restores["pod-2"], "nothing older is restored")
		assert.Contains(t, f.rt.created, "pod-2", "it boots cold")
	})
	t.Run("no Pod on the node", func(t *testing.T) {
		f := suspended(t)
		f.release()
		f.sandbox().OperatingMode = "Running"

		f.sp.now = func() time.Time { return time.Now().Add(DefaultSuspendKeepGrace) }
		f.sp.pass(t.Context())

		assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
		assert.Nil(t, f.shim.suspendRecord(ws1))
	})
}

// A Sandbox whose own requirement on a node's name the pin replaced has it in
// the annotation, so a release puts it back, and the node then finds nothing
// left to do, whether or not the requirement names this node.
func TestTheNodeAddsNothingToTermsAReleaseRestored(t *testing.T) {
	for name, values := range map[string][]string{"another node": {"node-2"}, "this node": {testNode}} {
		t.Run(name, func(t *testing.T) {
			f := newSuspendFixture(t)
			own := []corev1.NodeSelectorTerm{{MatchExpressions: userTerm.MatchExpressions, MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: values}}}}
			if name == "this node" {
				own[0].MatchFields[0].Operator = corev1.NodeSelectorOpIn
			}
			f.sandbox().NodeSelectorTerms = own
			f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
			require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
			f.release()
			require.Equal(t, own, f.sandbox().NodeSelectorTerms, "the release alone gives it back")

			f.sp.now = func() time.Time { return time.Now().Add(DefaultSuspendKeepGrace) }
			f.sp.pass(t.Context())

			require.Nil(t, f.shim.suspendRecord(ws1), "the setup: the pass discarded the snapshot")
			assert.Equal(t, own, f.sandbox().NodeSelectorTerms)
		})
	}
}

// A node that lost its record of a snapshot takes the pin off from what the
// annotation says, so a later suspend does not record it as the Sandbox's own
// and a release then leaves none.
func TestAPinWithoutARecordIsNotKeptByALaterRelease(t *testing.T) {
	lost := func(t *testing.T, edit func(*workspaceapi.SuspendSnapshot)) *suspendFixture {
		f := newSuspendFixture(t)
		f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
		require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
		named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
		require.NoError(t, err)
		edit(&named)
		f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot] = named.String()
		require.True(t, f.shim.forgetSuspend(ws1, "suspend-pod-1"), "the setup: the record is lost")
		f.sandbox().OperatingMode = "Running"
		startPod(t, f.client, "pod-2", "ctr-2")
		return f
	}

	f := lost(t, func(*workspaceapi.SuspendSnapshot) {})
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-2", "ctr-2"))
	require.True(t, suspendpin.Pinned(f.sandbox().NodeSelectorTerms, testNode), "the setup: pinned by the later suspend")
	f.release()
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, f.sandbox().NodeSelectorTerms)

	t.Run("an annotation of v0.3.2 says nothing, so the pin stays", func(t *testing.T) {
		f := lost(t, func(n *workspaceapi.SuspendSnapshot) { n.TemplateDigest = "" })
		assert.True(t, suspendpin.Pinned(f.sandbox().NodeSelectorTerms, testNode))
	})
}

// keep, the other half of a cut-off suspend: a Kill that finds its Sandbox no
// longer Suspended discards the record and has the next Pod boot cold.
func TestAKillAfterACutOffSuspendBootsTheNextPodCold(t *testing.T) {
	f := newSuspendFixture(t)
	require.NoError(t, f.shim.putSuspend(ws1, &suspendSnapshot{Handler: testHandler, Snapshot: snapshotRef{ID: "suspend-pod-1"}, ContainerID: "pod-1", SandboxUID: "sb-uid"}))
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	require.Nil(t, f.shim.suspendRecord(ws1), "the setup: the Kill discarded the record")

	f.shim.restores = restoresFrom{ID: "older"}
	startPod(t, f.client, "pod-2", "ctr-2")

	assert.Nil(t, f.rt.restores["pod-2"], "nothing older is restored")
	assert.Contains(t, f.rt.created, "pod-2", "it boots cold")
}

// Once a later suspend's memory is restored, the mark of an earlier release
// goes with that suspend's annotation and pin.
func TestARestoreTakesTheMarkOfAnEarlierReleaseOff(t *testing.T) {
	f := newSuspendFixture(t)
	f.sandbox().Annotations[workspaceapi.AnnotationSuspendReleased] = workspaceapi.SuspendReleased{Node: "node-2", SnapshotID: "suspend-gone"}.String()
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	f.sandbox().OperatingMode = "Running"
	startPod(t, f.client, "pod-2", "ctr-2")
	require.NotNil(t, f.rt.restores["pod-2"], "the setup: the later memory is restored")

	f.sp.pass(t.Context())

	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendReleased)
}

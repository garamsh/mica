package node

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeSnapshots holds SandboxSnapshots in memory as the API server would:
// each write bumps the version, one against an older version is a
// conflict, and one being deleted goes once its finalizers are off.
type fakeSnapshots struct {
	mu      sync.Mutex
	objects map[string]*workspaceapi.SandboxSnapshot
}

func newFakeSnapshots(snaps ...*workspaceapi.SandboxSnapshot) *fakeSnapshots {
	f := &fakeSnapshots{objects: map[string]*workspaceapi.SandboxSnapshot{}}
	for _, s := range snaps {
		f.add(s)
	}
	return f
}

func (f *fakeSnapshots) add(s *workspaceapi.SandboxSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s.ResourceVersion = "1"
	f.objects[s.Namespace+"/"+s.Name] = s
}

func (f *fakeSnapshots) get(t *testing.T, namespace, name string) *workspaceapi.SandboxSnapshot {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.objects[namespace+"/"+name]
	require.True(t, ok, "SandboxSnapshot %s/%s is held", namespace, name)
	return s.DeepCopy()
}

func (f *fakeSnapshots) has(namespace, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[namespace+"/"+name]
	return ok
}

// delete marks a SandboxSnapshot deleted, or removes one with no finalizer.
func (f *fakeSnapshots) delete(namespace, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.objects[namespace+"/"+name]
	if len(s.Finalizers) == 0 {
		delete(f.objects, namespace+"/"+name)
		return
	}
	now := metav1.Now()
	s.DeletionTimestamp = &now
	f.bumpLocked(s)
}

func (f *fakeSnapshots) bumpLocked(s *workspaceapi.SandboxSnapshot) {
	n, _ := strconv.Atoi(s.ResourceVersion)
	s.ResourceVersion = strconv.Itoa(n + 1)
}

func (f *fakeSnapshots) SandboxSnapshots(context.Context) ([]workspaceapi.SandboxSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []workspaceapi.SandboxSnapshot
	for _, key := range slices.Sorted(maps.Keys(f.objects)) {
		out = append(out, *f.objects[key].DeepCopy())
	}
	return out, nil
}

func (f *fakeSnapshots) SandboxSnapshot(_ context.Context, namespace, name string) (workspaceapi.SandboxSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.objects[namespace+"/"+name]
	if !ok {
		return workspaceapi.SandboxSnapshot{}, ErrSnapshotNotFound
	}
	return *s.DeepCopy(), nil
}

func (f *fakeSnapshots) write(snap *workspaceapi.SandboxSnapshot, change func(*workspaceapi.SandboxSnapshot)) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := snap.Namespace + "/" + snap.Name
	s, ok := f.objects[key]
	if !ok {
		return "", ErrSnapshotNotFound
	}
	if s.ResourceVersion != snap.ResourceVersion {
		return "", ErrSnapshotConflict
	}
	change(s)
	if s.DeletionTimestamp != nil && len(s.Finalizers) == 0 {
		delete(f.objects, key)
		return "", nil
	}
	f.bumpLocked(s)
	return s.ResourceVersion, nil
}

func (f *fakeSnapshots) SetSnapshotFinalizers(_ context.Context, snap *workspaceapi.SandboxSnapshot, finalizers []string) (string, error) {
	return f.write(snap, func(s *workspaceapi.SandboxSnapshot) { s.Finalizers = slices.Clone(finalizers) })
}

func (f *fakeSnapshots) SetSnapshotStatus(_ context.Context, snap *workspaceapi.SandboxSnapshot) (string, error) {
	var st workspaceapi.SandboxSnapshotStatus
	snap.Status.DeepCopyInto(&st)
	return f.write(snap, func(s *workspaceapi.SandboxSnapshot) { s.Status = st })
}

const testNode = "node-1"

func sandboxSnapshot(namespace, name, sandbox, uid string) *workspaceapi.SandboxSnapshot {
	return &workspaceapi.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid), Generation: 1},
		Spec:       workspaceapi.SandboxSnapshotSpec{SandboxName: sandbox},
	}
}

type snapshotFixture struct {
	rt        *fakeRuntime
	shim      *Shim
	client    v1alpha1.ShimServiceClient
	snapshots *fakeSnapshots
	sandboxes *fakeSandboxes
	cluster   *fakeCluster
	sn        *Snapshotter
	// cgroup is the cgroup path createPod gives a container.
	cgroup string
}

// snapshotPod is the snapshot fixture's Pod of uid, with limits.
func snapshotPod(uid string) *Pod {
	p := podWithMemory(uid, "1Gi")
	p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi")}
	return p
}

// newSnapshotFixture runs Pod team-a/ws-1 as pod-1 and ctr-1 on a node
// whose cluster holds its Sandbox and the snapshots given.
func newSnapshotFixture(t *testing.T, snaps ...*workspaceapi.SandboxSnapshot) *snapshotFixture {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, t.TempDir()+"/state.json", rt, rt.serve(t))
	f := &snapshotFixture{
		rt: rt, shim: shim, client: shimClient(t, path), snapshots: newFakeSnapshots(snaps...),
		sandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {ResourceVersion: "1", Annotations: map[string]string{}}}},
		cluster: newFakeCluster(map[string]*Pod{
			"team-a/ws-1": snapshotPod("uid-1"), "team-a/ws-2": snapshotPod("uid-2"),
		}),
	}
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, f.cluster))
	f.sn = NewSnapshotter(shim, f.snapshots, f.sandboxes, f.cluster, testNode, 0, testLog())
	startPod(t, f.client, "pod-1", "ctr-1")
	return f
}

// sandboxFrom adds Sandbox team-a/name annotated to be created from the
// SandboxSnapshot named from.
func (f *snapshotFixture) sandboxFrom(name, from string) {
	f.sandboxes.objects[nodeapi.Sandbox{Namespace: "team-a", Name: name}] = &SandboxObject{
		ResourceVersion: "1", Annotations: map[string]string{workspaceapi.AnnotationFromSnapshot: from},
	}
}

// createPod creates and starts, through the shim API, the sandbox and
// container of Pod team-a/name, answering the container's create's error.
func (f *snapshotFixture) createPod(t *testing.T, sandbox, id, name, uid string) error {
	t.Helper()
	f.cluster.mu.Lock()
	f.cluster.pods["team-a/"+name] = snapshotPod(uid)
	f.cluster.mu.Unlock()
	return f.createPodFromSpec(t, sandbox, id, []byte(strings.NewReplacer(`"ws-1"`, `"`+name+`"`, `"uid-1"`, `"`+uid+`"`).Replace(testSpec)))
}

// createPodFromSpec creates and starts, through the shim API, the sandbox and
// container of the Pod spec names, answering the container's create's error.
func (f *snapshotFixture) createPodFromSpec(t *testing.T, sandbox, id string, spec []byte) error {
	t.Helper()
	ctx := t.Context()
	_, err := f.client.Create(ctx, &v1alpha1.CreateRequest{ContainerId: sandbox, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec, CgroupPath: f.cgroup})
	if err != nil {
		return err
	}
	_, err = f.client.Start(ctx, &v1alpha1.StartRequest{ContainerId: sandbox})
	require.NoError(t, err)
	if _, err := f.client.Create(ctx, &v1alpha1.CreateRequest{ContainerId: id, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec}); err != nil {
		return err
	}
	_, err = f.client.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
	return nil
}

func readyOf(s *workspaceapi.SandboxSnapshot) *metav1.Condition {
	return meta.FindStatusCondition(s.Status.Conditions, workspaceapi.ConditionReady)
}

func TestASandboxSnapshotIsTakenRestoredIntoANewSandboxAndDeleted(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))

	snap := f.snapshots.get(t, "team-a", "snap")
	ready := readyOf(snap)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status, ready.Message)
	assert.Equal(t, workspaceapi.ReasonTaken, ready.Reason)
	assert.True(t, snap.Ready())
	assert.True(t, snap.HasFinalizer(), "the finalizer holds it until its snapshot is deleted")
	assert.Equal(t, testNode, snap.Status.Node)
	assert.Equal(t, testHandler, snap.Status.Handler)
	assert.Equal(t, "sandbox-snapshot-u1", snap.Status.SnapshotID)
	assert.Equal(t, fakeDigest("sandbox-snapshot-u1"), snap.Status.Digest)
	assert.Equal(t, testDigest, snap.Status.ImageDigest)
	assert.EqualValues(t, fakeMemory, snap.Status.SizeBytes)
	require.NotNil(t, snap.Status.TakenAt)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"), "the snapshotted VM runs on")

	require.NoError(t, f.sn.pass(t.Context()))
	assert.Len(t, slices.DeleteFunc(f.rt.callsMade(), func(c string) bool { return !strings.HasPrefix(c, "SnapshotMachine ") }), 1, "a ready snapshot is not taken again")

	f.sandboxFrom("ws-2", "snap")
	require.NoError(t, f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2"))
	restore := f.rt.restores["pod-2"]
	require.NotNil(t, restore, "the new Sandbox's VM is restored")
	assert.Equal(t, "sandbox-snapshot-u1", restore.GetSnapshotId())
	assert.Equal(t, fakeDigest("sandbox-snapshot-u1"), restore.GetSnapshotDigest())
	assert.Equal(t, "ws-2", restore.GetHostname(), "with an identity of its own")
	assert.NotContains(t, f.rt.created, "pod-2", "and not booted")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-2"))
	st, err := f.client.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())

	f.snapshots.delete("team-a", "snap")
	require.True(t, f.snapshots.has("team-a", "snap"), "the finalizer holds it")
	require.NoError(t, f.sn.pass(t.Context()))
	assert.False(t, f.snapshots.has("team-a", "snap"), "it goes once its snapshot is deleted")
	assert.Empty(t, f.rt.heldSnapshots(), "the snapshot is deleted on micad, blobs and all")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-2"), "a VM restored from it runs on")
}

func TestARestoreFromASnapshotRunsInThePodsCgroup(t *testing.T) {
	const cgroup = "kubepods-pod2.slice:cri-containerd:ctr-2"
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))
	f.cgroup = cgroup
	f.sandboxFrom("ws-2", "snap")
	require.NoError(t, f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2"))
	f.rt.mu.Lock()
	restore := f.rt.restores["pod-2"]
	f.rt.mu.Unlock()
	require.NotNil(t, restore)
	assert.Equal(t, cgroup, restore.GetCgroup())
}

// The Pod's probes annotation is checked before the restore, so a malformed
// one is refused as on a booted VM, and a restored VM keeps the probes its
// snapshot recorded, since a restore takes none.
func TestARestoreChecksThePodsProbesFirst(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))
	f.sandboxFrom("ws-2", "snap")
	podSpec := func(probes string) []byte {
		return []byte(strings.NewReplacer(`"ws-1"`, `"ws-2"`, `"uid-1"`, `"uid-2"`).Replace(string(specWithProbes(t, probes))))
	}

	err := f.createPodFromSpec(t, "pod-2", "ctr-2", podSpec(`[{"name":"http","httpGet":{"port":8080,"path":"healthz"}}]`))
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a malformed annotation on a restore: %v", err)
	assert.ErrorContains(t, err, AnnotationProbes)
	_, err = f.client.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-2"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a refused create holds nothing")
	assert.Empty(t, f.rt.restores, "and restores nothing")

	require.NoError(t, f.createPodFromSpec(t, "pod-3", "ctr-3", podSpec(testProbes)))
	f.rt.mu.Lock()
	restore := f.rt.restores["pod-3"]
	f.rt.mu.Unlock()
	require.NotNil(t, restore, "a well-formed annotation restores the VM")
	assert.NotContains(t, f.rt.created, "pod-3", "and does not boot it")
}

func TestARestoreNamesOnlyASnapshotOfTheSandboxsOwnNamespace(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-b", "snap", "ws-9", "u9"))
	other := f.snapshots.get(t, "team-b", "snap")
	other.Status = workspaceapi.SandboxSnapshotStatus{Node: testNode, Handler: testHandler, SnapshotID: "s9", Digest: fakeDigest("s9"),
		Conditions: []metav1.Condition{{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken}}}
	f.snapshots.add(other)

	for name, from := range map[string]string{"ws-2": "team-b/snap", "ws-3": "snap"} {
		f.sandboxFrom(name, from)
		err := f.createPod(t, "pod-"+name, "ctr-"+name, name, "uid-"+name)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%s from %q: %v", name, from, err)
		_, err = f.client.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-" + name})
		assert.Equal(t, codes.NotFound, status.Code(err), "a refused create holds nothing")
	}
	assert.Empty(t, f.rt.restores)
}

func TestARestoreWaitsForAReadySnapshotOfThisNodeAndImage(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	f.sandboxFrom("ws-2", "snap")
	err := f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "not taken yet: %v", err)

	require.NoError(t, f.sn.pass(t.Context()))
	snap := f.snapshots.get(t, "team-a", "snap")
	snap.Status.Node = "node-2"
	f.snapshots.add(snap)
	err = f.createPod(t, "pod-3", "ctr-3", "ws-2", "uid-3")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "held on another node: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "node-2")

	snap.Status.Node, snap.Status.Images = testNode, map[string]string{"ws": "sha256:" + strings.Repeat("e", 64)}
	f.snapshots.add(snap)
	err = f.createPod(t, "pod-4", "ctr-4", "ws-2", "uid-4")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "of another image: %v", err)
	assert.Empty(t, f.rt.restores)
}

// A SandboxSnapshot states the limits of the VM it was taken of, and a Pod of
// others is refused naming both sizes; one an earlier release took states none.
func TestARestoreOfASandboxSnapshotIntoOtherLimitsIsRefused(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))
	snap := f.snapshots.get(t, "team-a", "snap")
	require.NotNil(t, snap.Status.Limits)
	assert.Equal(t, workspaceapi.Limits{CPU: "2", Memory: "2Gi"}, snap.Status.Limits.Containers["ws"])

	snap.Status.Limits.Containers["ws"] = workspaceapi.Limits{CPU: "2", Memory: "3Gi"}
	f.snapshots.add(snap)
	f.sandboxFrom("ws-2", "snap")
	err := f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "container ws: memory 3Gi, now 2Gi")
	assert.Empty(t, f.rt.restores)

	snap.Status.Limits = nil
	f.snapshots.add(snap)
	require.NoError(t, f.createPod(t, "pod-3", "ctr-3", "ws-2", "uid-3"))
	assert.NotNil(t, f.rt.restores["pod-3"])

	// The VM's limits are not known, so a snapshot of it states none.
	f.snapshots.add(sandboxSnapshot("team-a", "again", "ws-2", "u2"))
	require.NoError(t, f.sn.pass(t.Context()))
	again := f.snapshots.get(t, "team-a", "again")
	require.True(t, again.Ready(), "the setup: %v", again.Status.Conditions)
	assert.Nil(t, again.Status.Limits)
}

func TestASnapshotNamedByAnotherIDIsNeitherRestoredNorDeleted(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"), sandboxSnapshot("team-a", "mine", "ws-1", "u2"))
	require.NoError(t, f.sn.pass(t.Context()))
	require.ElementsMatch(t, []string{"sandbox-snapshot-u1", "sandbox-snapshot-u2"}, f.rt.heldSnapshots())

	mine := f.snapshots.get(t, "team-a", "mine")
	mine.Status.SnapshotID, mine.Status.Digest = "sandbox-snapshot-u1", fakeDigest("sandbox-snapshot-u1")
	f.snapshots.add(mine)
	f.sandboxFrom("ws-2", "mine")
	err := f.createPod(t, "pod-2", "ctr-2", "ws-2", "uid-2")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a status naming another snapshot is not restored: %v", err)
	assert.Empty(t, f.rt.restores)

	f.snapshots.delete("team-a", "mine")
	require.NoError(t, f.sn.pass(t.Context()))
	assert.False(t, f.snapshots.has("team-a", "mine"))
	assert.Equal(t, []string{"sandbox-snapshot-u1"}, f.rt.heldSnapshots(), "only its own snapshot is deleted, not the one its status names")
}

func TestAFailedSnapshotStaysInTheConditionAndIsNotTriedAgain(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	f.rt.set(func() {
		f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED, "the snapshot store is full")
	})
	require.NoError(t, f.sn.pass(t.Context()))
	require.NoError(t, f.sn.pass(t.Context()))

	snap := f.snapshots.get(t, "team-a", "snap")
	ready := readyOf(snap)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, workspaceapi.ReasonSnapshotFailed, ready.Reason)
	assert.Contains(t, ready.Message, "the snapshot store is full")
	assert.False(t, snap.Ready())
	assert.Len(t, slices.DeleteFunc(f.rt.callsMade(), func(c string) bool { return !strings.HasPrefix(c, "SnapshotMachine ") }), 1)

	f.snapshots.delete("team-a", "snap")
	require.NoError(t, f.sn.pass(t.Context()))
	assert.False(t, f.snapshots.has("team-a", "snap"), "a failed one is let go when deleted")
}

func TestASandboxWithADeviceHasNoSnapshot(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	f.cluster.pods["team-a/ws-1"].Spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	require.NoError(t, f.sn.pass(t.Context()))

	snap := f.snapshots.get(t, "team-a", "snap")
	ready := readyOf(snap)
	require.NotNil(t, ready)
	assert.Equal(t, workspaceapi.ReasonDeviceAttached, ready.Reason)
	assert.Contains(t, ready.Message, "nvidia.com/gpu")
	assert.False(t, snap.HasFinalizer(), "nothing is held")
	for _, c := range f.rt.callsMade() {
		assert.False(t, strings.HasPrefix(c, "SnapshotMachine "), "no snapshot is asked: %s", c)
	}
}

func TestASnapshotOfASandboxAnotherNodeRunsIsLeftToIt(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-elsewhere", "u1"))
	require.NoError(t, f.sn.pass(t.Context()))
	snap := f.snapshots.get(t, "team-a", "snap")
	assert.Empty(t, snap.Status.Node)
	assert.Nil(t, readyOf(snap))
	assert.False(t, snap.HasFinalizer())
}

func TestDeviceRefusal(t *testing.T) {
	assert.Empty(t, deviceRefusal(podWithMemory("u", "1Gi").Spec))
	spec := corev1.PodSpec{
		Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), "hugepages-2Mi": resource.MustParse("2Mi"), "example.com/fpga": resource.MustParse("1")},
			Limits:   corev1.ResourceList{"example.com/fpga": resource.MustParse("1")},
		}}},
		ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu"}},
	}
	assert.Equal(t, "the Pod asks for devices, which have no snapshot: example.com/fpga, resource claim gpu", deviceRefusal(spec))
}

// A node agent leaves alone another node's SandboxSnapshot being deleted,
// whether or not the cluster still holds that node: its node agent, or
// mica-controller once the node is gone, lets it go. The control is this
// node's own, let go in the same pass.
func TestAnotherNodesSnapshotIsLeftAlone(t *testing.T) {
	other := sandboxSnapshot("team-a", "other", "ws-elsewhere", "u1")
	other.Finalizers = []string{workspaceapi.SnapshotFinalizer}
	other.Status.Node, other.Status.Handler, other.Status.SnapshotID = "node-b", testHandler, snapshotIDOf(other)
	own := sandboxSnapshot("team-a", "own", "ws-1", "u2")
	own.Finalizers = []string{workspaceapi.SnapshotFinalizer}
	own.Status.Node, own.Status.Handler, own.Status.SnapshotID = testNode, testHandler, snapshotIDOf(own)
	f := newSnapshotFixture(t, other, own)
	f.snapshots.delete("team-a", "other")
	f.snapshots.delete("team-a", "own")
	require.True(t, f.snapshots.has("team-a", "other"), "the setup: the finalizer holds it")
	require.True(t, f.snapshots.has("team-a", "own"), "the setup: the finalizer holds it")

	require.NoError(t, f.sn.pass(t.Context()))
	assert.True(t, f.snapshots.has("team-a", "other"), "another node's SandboxSnapshot keeps its finalizer")
	assert.False(t, f.snapshots.has("team-a", "own"), "this node's own is let go")
	assert.NotContains(t, f.rt.callsMade(), "DeleteSnapshot "+snapshotIDOf(other), "this node's micad holds none of it")
}

package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// fakeCluster is the API server's Pods and Sandboxes as the DiskSleeper
// reads and changes them: a resize changes the Pod's spec, and kubelet's
// answer to it is set by the test.
type fakeCluster struct {
	mu        sync.Mutex
	pods      map[string]*Pod
	resizes   []string
	suspended []nodeapi.Sandbox
	refuse    bool
	// asked counts every ResizeMemory, refused or not, and suspends every
	// SuspendSandbox; sandboxGone answers each SuspendSandbox not found.
	asked       int
	suspends    int
	sandboxGone bool
}

// podWithMemory is a Pod of one container "ws" requesting memory, which
// kubelet holds.
func podWithMemory(uid, memory string) *Pod {
	q := resource.MustParse(memory)
	return &Pod{
		UID: uid,
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "ws", Image: "registry.example/ws/base@" + testDigest, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: q}},
		}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "ws", Resources: &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: q}},
		}}},
	}
}

func newFakeCluster(pods map[string]*Pod) *fakeCluster { return &fakeCluster{pods: pods} }

func (f *fakeCluster) Pod(_ context.Context, namespace, name string) (Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pods[namespace+"/"+name]
	if !ok {
		return Pod{}, ErrPodNotFound
	}
	return Pod{UID: p.UID, Annotations: maps.Clone(p.Annotations), Spec: *p.Spec.DeepCopy(), Status: *p.Status.DeepCopy()}, nil
}

func (f *fakeCluster) ResizeMemory(_ context.Context, namespace, name, container string, request resource.Quantity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.refuse {
		return fmt.Errorf("%w: the Pod's QoS class would change", ErrResizeRefused)
	}
	p := f.pods[namespace+"/"+name]
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == container {
			p.Spec.Containers[i].Resources.Requests[corev1.ResourceMemory] = request
		}
	}
	f.resizes = append(f.resizes, namespace+"/"+name+" "+container+"="+request.String())
	return nil
}

func (f *fakeCluster) SuspendSandbox(_ context.Context, ref nodeapi.Sandbox) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspends++
	if f.sandboxGone {
		return ErrSandboxNotFound
	}
	f.suspended = append(f.suspended, ref)
	return nil
}

// kubelet answers the Pod's resize: pending with reason, or, with none, in
// effect as the spec asks.
func (f *fakeCluster) kubelet(pod, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pods[pod]
	p.Status.Conditions = nil
	if reason != "" {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: reason, Message: "node has not enough memory"}}
		return
	}
	p.Status.ContainerStatuses[0].Resources.Requests[corev1.ResourceMemory] = p.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory]
}

func (f *fakeCluster) request(pod string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.pods[pod].Spec.Containers[0].Resources.Requests[corev1.ResourceMemory]
	return q.String()
}

func (f *fakeCluster) suspendedSandboxes() []nodeapi.Sandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.suspended)
}

// record answers a copy of a container's record.
func record(t *testing.T, shim *Shim, id string) container {
	t.Helper()
	shim.mu.Lock()
	defer shim.mu.Unlock()
	c, ok := shim.recs.Containers[id]
	require.True(t, ok, "container %s is held", id)
	out := *c
	if c.Disk != nil {
		d := *c.Disk
		out.Disk = &d
	}
	if c.Memory != nil {
		m := *c.Memory
		out.Memory = &m
	}
	return out
}

// startPodNamed creates and starts, on shim, a sandbox and its container
// whose Pod is team-a/name of uid.
func startPodNamed(t *testing.T, api *Shim, sandbox, id, name, uid string) {
	t.Helper()
	spec := []byte(strings.NewReplacer(`"ws-1"`, `"`+name+`"`, `"uid-1"`, `"`+uid+`"`).Replace(testSpec))
	if cluster, ok := api.pods.(*fakeCluster); ok {
		cluster.mu.Lock()
		if _, held := cluster.pods["team-a/"+name]; !held {
			cluster.pods["team-a/"+name] = podWithMemory(uid, "1Gi")
		}
		cluster.mu.Unlock()
	}
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: sandbox, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: sandbox})
	require.NoError(t, err)
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: id, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
}

// execLines runs a command through the node API and answers its events.
func execLines(t *testing.T, resp *http.Response) []nodeapi.ExecEvent {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var events []nodeapi.ExecEvent
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var e nodeapi.ExecEvent
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &e))
		events = append(events, e)
	}
	return events
}

// TestSnapshotShrinkGrowRestore takes a VM through the node-disk depth: it
// is paused, moved to the disk once asleep for the disk time, its Pod's
// request is shrunk, a wake restores it into a new Machine on the reserve
// with its network policy, and the grow back takes it off the reserve.
func TestSnapshotShrinkGrowRestore(t *testing.T) {
	cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
	srv, rt, _, shim := newNodeAPIWith(t, cluster)
	policy := &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{Prefix: "10.1.0.0/16", Protocol: v1alpha2.Protocol_PROTOCOL_TCP}}}
	rt.mu.Lock()
	rt.policies["pod-1"] = policy
	rt.mu.Unlock()
	clock := newTestClock()
	shim.sleep.now = clock.now
	sandboxes := sandboxesWithWs1()
	r := NewReporter(shim, sandboxes, "", time.Hour, testLog())
	r.now = clock.now
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1.4.0"})
	r.report(t.Context())
	d := NewDiskSleeper(shim, DiskSleeperOptions{
		After: 30 * time.Minute, Reserve: 1 << 30, SleepRequest: resource.MustParse("16Mi"),
		Pods: cluster, Resizer: cluster, Interval: time.Hour,
	}, testLog())

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	clock.advance(29 * time.Minute)
	d.pass(t.Context())
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-1"), "a VM asleep for less than the disk time stays in memory")
	assert.Equal(t, "1Gi", cluster.request("team-a/ws-1"))

	clock.advance(time.Minute)
	movedAt := clock.now()
	d.pass(t.Context())
	assert.False(t, rt.exists("pod-1"), "the snapshotted Machine is ended")
	assert.Equal(t, []string{"pod-1-s0"}, rt.heldSnapshots())
	assert.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the Pod's request is shrunk")
	rec := record(t, shim, "pod-1")
	require.NotNil(t, rec.Disk)
	assert.True(t, rec.Disk.Ended)
	assert.Equal(t, &podMemory{Requests: map[string]string{"ws": "1Gi"}, Shrunk: true}, rec.Memory)

	r.report(t.Context())
	c := meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep)
	require.NotNil(t, c)
	assert.Equal(t, ReasonNodeSnapshot, c.Reason)
	assert.Equal(t, "asleep in memory for 30m0s", c.Message)
	assert.True(t, c.LastTransitionTime.Time.Equal(movedAt))
	assert.Equal(t, metav1.ConditionTrue, guestCondition(t, sandboxes).Status, "the guest's report stands while it sleeps on the disk")

	time.Sleep(50 * time.Millisecond)
	state, err := shim.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "a VM on the disk is not an ended container")

	clock.advance(time.Hour)
	require.Equal(t, http.StatusOK, call(t, srv, "bob", sandboxPath+"/wake", "").StatusCode)
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1-r1"))
	rt.mu.Lock()
	restore := rt.restores["pod-1-r1"]
	rt.mu.Unlock()
	assert.Equal(t, fakeDigest("pod-1-s0"), restore.GetSnapshotDigest())
	assert.Equal(t, policy.GetIngress()[0].GetPrefix(), restore.GetNetworkPolicy().GetIngress()[0].GetPrefix(), "the restore applies the Machine's policy")
	rec = record(t, shim, "pod-1")
	assert.Nil(t, rec.Disk)
	assert.Equal(t, "pod-1-r1", rec.MachineID)
	assert.Equal(t, uint64(fakeMemory), rec.Memory.Reserve, "the woken VM runs on the reserve")
	assert.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the wake does not wait for the grow")

	events := execLines(t, call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","back"]}`))
	require.Len(t, events, 2)
	assert.Equal(t, "back\n", string(events[0].Data))
	assert.Contains(t, rt.callsMade(), "Exec pod-1-r1 echo back")

	d.pass(t.Context())
	assert.Equal(t, "1Gi", cluster.request("team-a/ws-1"), "the grow is asked")
	assert.Empty(t, rt.heldSnapshots(), "the restored VM's snapshot is deleted")
	assert.Equal(t, uint64(fakeMemory), record(t, shim, "pod-1").Memory.Reserve, "the VM stays on the reserve until kubelet holds the grow")

	cluster.kubelet("team-a/ws-1", "")
	d.pass(t.Context())
	assert.Nil(t, record(t, shim, "pod-1").Memory, "a grow in effect takes the VM off the reserve")

	r.report(t.Context())
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep))
	state, err = shim.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus())
}

// TestAShortReserveMovesTheLongestSleeperToTheDisk wakes a VM from the disk
// onto a reserve too small for it: the VM that has slept in memory longest
// is moved to the disk, the next is not, a Deferred grow keeps the woken VM
// on the reserve and an Infeasible one suspends its Sandbox.
func TestAShortReserveMovesTheLongestSleeperToTheDisk(t *testing.T) {
	cluster := newFakeCluster(map[string]*Pod{
		"team-a/ws-1": podWithMemory("uid-1", "1Gi"),
		"team-a/ws-2": podWithMemory("uid-2", "1Gi"),
		"team-a/ws-3": podWithMemory("uid-3", "1Gi"),
	})
	srv, rt, _, shim := newNodeAPIWith(t, cluster)
	startPodNamed(t, shim, "pod-2", "ctr-2", "ws-2", "uid-2")
	startPodNamed(t, shim, "pod-3", "ctr-3", "ws-3", "uid-3")
	clock := newTestClock()
	shim.sleep.now = clock.now
	d := NewDiskSleeper(shim, DiskSleeperOptions{Reserve: 0, SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())

	pause := func(name string) {
		v, _ := shim.vmOf(nodeapi.Sandbox{Namespace: "team-a", Name: name})
		require.NotNil(t, v)
		_, err := pauseVM(t.Context(), v, "test")
		require.NoError(t, err)
	}
	pause("ws-2")
	clock.advance(time.Minute)
	pause("ws-3")
	clock.advance(time.Minute)
	pause("ws-1")
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	d.pass(t.Context())
	require.True(t, rt.exists("pod-2"), "a reserve not overdrawn moves nothing")
	require.Equal(t, "16Mi", cluster.request("team-a/ws-1"))

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	d.pass(t.Context())
	assert.Equal(t, "1Gi", cluster.request("team-a/ws-1"), "the grow is asked")
	assert.False(t, rt.exists("pod-2"), "the longest sleeper is moved to the disk")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-3"), "one VM's memory covers the woken one")
	require.NotNil(t, record(t, shim, "pod-1").Memory)
	assert.True(t, record(t, shim, "pod-1").Memory.Covered)

	cluster.kubelet("team-a/ws-1", corev1.PodReasonDeferred)
	d.pass(t.Context())
	assert.Equal(t, "16Mi", cluster.request("team-a/ws-2"), "the moved VM's Pod is shrunk")
	rec := record(t, shim, "pod-1")
	require.NotNil(t, rec.Memory)
	assert.Equal(t, uint64(fakeMemory), rec.Memory.Reserve, "a Deferred grow keeps the VM on the reserve")
	assert.Empty(t, cluster.suspendedSandboxes())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-3"), "a covered VM moves no other")

	cluster.kubelet("team-a/ws-1", corev1.PodReasonInfeasible)
	d.pass(t.Context())
	assert.Equal(t, []nodeapi.Sandbox{ws1}, cluster.suspendedSandboxes(), "an Infeasible grow suspends the Sandbox")
	d.pass(t.Context())
	assert.Len(t, cluster.suspendedSandboxes(), 1, "the Sandbox is suspended once")
}

// TestAWakeAdoptsARestoreTheRecordsLost restores the VM on micad as a wake
// would, without the records learning of it, as a node agent ended between
// the two leaves it: the next wake takes that Machine and restores nothing.
func TestAWakeAdoptsARestoreTheRecordsLost(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	shim.update("pod-1", func(c *container) {
		c.Restores++
		c.Disk.Restoring = restoredID(c)
	})
	client := rt.serve(t)
	_, err = client.RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: "pod-1-r1", RequestId: "lost", SnapshotId: "pod-1-s0", SnapshotDigest: fakeDigest("pod-1-s0")})
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	restores := slices.DeleteFunc(rt.callsMade(), func(call string) bool { return !strings.HasPrefix(call, "RestoreMachine ") })
	assert.Equal(t, []string{"RestoreMachine pod-1-r1 pod-1-s0"}, restores, "the wake restores nothing more")
	assert.Equal(t, "pod-1-r1", record(t, shim, "pod-1").MachineID)
}

// TestAWakeRestoresIntoTheContainersCgroup wakes a VM from the disk: the
// restore names the container's cgroup, as its create did, to a micad whose
// release takes a restore's cgroup, and none to an older one.
func TestAWakeRestoresIntoTheContainersCgroup(t *testing.T) {
	const cgroup = "kubepods-pod1.slice:cri-containerd:ctr-1"
	for name, c := range map[string]struct {
		release uint32
		want    string
	}{
		"current release": {v1alpha2.Release, cgroup},
		fmt.Sprintf("release %d", restoreCgroupRelease-1): {restoreCgroupRelease - 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
			shim.update("pod-1", func(c *container) { c.CgroupPath = cgroup })
			rt.mu.Lock()
			rt.release = c.release
			rt.mu.Unlock()
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
			_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
			require.NoError(t, err)

			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
			rt.mu.Lock()
			restore := rt.restores["pod-1-r1"]
			rt.mu.Unlock()
			require.NotNil(t, restore, "the wake restores the VM")
			assert.Equal(t, c.want, restore.GetCgroup())
		})
	}
}

// TestAContainerOnTheDiskIsKilledAndDeletedWithItsSnapshot kills a container
// whose VM sleeps on the disk: it ends with the signal at once, and the
// delete of its sandbox deletes the snapshot.
func TestAContainerOnTheDiskIsKilledAndDeletedWithItsSnapshot(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	require.Equal(t, []string{"pod-1-s0"}, rt.heldSnapshots())

	ctx := t.Context()
	_, err = shim.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	waited, err := shim.Wait(waitCtx, &v1alpha1.WaitRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, uint32(137), waited.GetExit().GetStatus())
	_, err = shim.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.NotEmpty(t, rt.heldSnapshots(), "the VM is the sandbox's")
	_, err = shim.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
	require.NoError(t, err)
	_, err = shim.Wait(waitCtx, &v1alpha1.WaitRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	_, err = shim.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	assert.Empty(t, rt.heldSnapshots())
}

// TestOnlyAPausedVMGoesToTheDisk refuses a running VM, with a paused one as
// the control.
func TestOnlyAPausedVMGoesToTheDisk(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.ErrorIs(t, err, errNotAsleep)
	assert.True(t, rt.exists("pod-1"))
	assert.Empty(t, rt.heldSnapshots())

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	_, err = shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	assert.False(t, rt.exists("pod-1"))
}

// TestAVMInUseStaysInMemory keeps a paused VM with a use open in memory past
// the disk time, and moves it once the use ends.
func TestAVMInUseStaysInMemory(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	clock := newTestClock()
	shim.sleep.now = clock.now
	d := NewDiskSleeper(shim, DiskSleeperOptions{After: time.Minute, Interval: time.Hour}, testLog())
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	done := shim.sleep.use("pod-1")
	clock.advance(time.Hour)
	d.pass(t.Context())
	assert.True(t, rt.exists("pod-1"), "an open use keeps the VM in memory")
	done()
	d.pass(t.Context())
	assert.False(t, rt.exists("pod-1"))
}

func TestShrinkable(t *testing.T) {
	sleep := resource.MustParse("16Mi")
	requests, refused := shrinkable(*podWithMemory("u", "1Gi"), sleep)
	assert.Equal(t, "", refused, "the control: a Pod of one container requesting more than the sleep request")
	require.Len(t, requests, 1)
	oneGi := requests["ws"]
	assert.Equal(t, "1Gi", oneGi.String())

	// A Pod of two containers shrinks the main one to the sleep request and
	// the other to 1Mi.
	two := podWithMemory("u", "1Gi")
	side := corev1.Container{Name: "side", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}}}
	two.Spec.Containers = append(two.Spec.Containers, side)
	requests, refused = shrinkable(*two, sleep)
	assert.Empty(t, refused)
	assert.Equal(t, []string{"side", "ws"}, slices.Sorted(maps.Keys(requests)))
	assert.Equal(t, sleep, sleepTarget("ws", "ws", sleep), "the main container's")
	assert.Equal(t, resource.MustParse("1Mi"), sleepTarget("side", "ws", sleep), "any other's")
	two.Annotations = map[string]string{annotationDefaultContainer: "side"}
	assert.Equal(t, sleep, sleepTarget("side", newLayout(two.Spec, two.Annotations, nil).Main, sleep), "the annotation names the main container")

	restarts := podWithMemory("u", "1Gi")
	restarts.Spec.Containers[0].ResizePolicy = []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer}}
	none := podWithMemory("u", "1Gi")
	none.Spec.Containers[0].Resources.Requests = nil
	small := podWithMemory("u", "16Mi")
	for name, pod := range map[string]*Pod{"restart on resize": restarts, "no request": none, "no more than the sleep request": small} {
		_, refused := shrinkable(*pod, sleep)
		assert.NotEmpty(t, refused, name)
	}
}

// TestARefusedShrinkIsNotAskedAgain records the API server's refusal and
// leaves the Pod as it is, and a wake then needs no grow.
func TestARefusedShrinkIsNotAskedAgain(t *testing.T) {
	cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
	cluster.refuse = true
	srv, _, _, shim := newNodeAPIWith(t, cluster)
	d := NewDiskSleeper(shim, DiskSleeperOptions{SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	d.pass(t.Context())
	d.pass(t.Context())
	rec := record(t, shim, "pod-1")
	require.NotNil(t, rec.Memory)
	assert.Contains(t, rec.Memory.Refused, "QoS")
	assert.False(t, rec.Memory.Shrunk)
	assert.Empty(t, cluster.resizes)

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	assert.Nil(t, record(t, shim, "pod-1").Memory, "a Pod never shrunk has nothing to grow")
}

// A Machine a restore made, which the records lost as a node agent ended
// between the two leaves it, is adopted by the next pass, with no wake: the
// VM runs, so it is no longer held asleep on the disk. The control is the
// same pass with no such Machine, which leaves the VM on the disk.
func TestAPassAdoptsARestoreTheRecordsLost(t *testing.T) {
	for name, lost := range map[string]bool{"a restore lost": true, "no restore": false} {
		t.Run(name, func(t *testing.T) {
			srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
			d := NewDiskSleeper(shim, DiskSleeperOptions{Interval: time.Hour}, testLog())
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
			_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
			require.NoError(t, err)
			shim.update("pod-1", func(c *container) {
				c.Restores++
				c.Disk.Restoring = restoredID(c)
			})
			if lost {
				_, err = rt.serve(t).RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: "pod-1-r1", RequestId: "lost", SnapshotId: "pod-1-s0", SnapshotDigest: fakeDigest("pod-1-s0")})
				require.NoError(t, err)
			}

			d.pass(t.Context())
			rec := record(t, shim, "pod-1")
			if lost {
				assert.Nil(t, rec.Disk, "the VM runs: it is not asleep on the disk")
				assert.Equal(t, "pod-1-r1", rec.MachineID)
			} else {
				assert.NotNil(t, rec.Disk)
				assert.Equal(t, "pod-1", rec.MachineID)
			}
		})
	}
}

// A VM whose Pod's request is shrunk runs on the wake reserve however it
// wakes: here its snapshotted Machine, not yet ended, is resumed rather than
// restored. The control is TestSnapshotShrinkGrowRestore's restore, which
// puts the VM on the reserve too.
func TestAResumedVMWhosePodIsShrunkRunsOnTheReserve(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	shim.update("pod-1", func(c *container) {
		c.Disk = &diskSleep{Snapshot: snapshotRef{ID: "pod-1-s0", Digest: fakeDigest("pod-1-s0")}, MemoryBytes: fakeMemory}
		c.Memory = &podMemory{Requests: map[string]string{"ws": "1Gi"}, Shrunk: true}
	})
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-1"), "the setup: the snapshotted Machine is not ended")

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	rec := record(t, shim, "pod-1")
	require.Nil(t, rec.Disk)
	assert.Equal(t, "pod-1", rec.MachineID, "the Machine is resumed, not restored")
	require.NotNil(t, rec.Memory)
	assert.True(t, rec.Memory.Shrunk)
	assert.Equal(t, uint64(fakeMemory), rec.Memory.Reserve, "a VM above its shrunk request runs on the reserve")
}

// A grow the API server refuses is not asked again each pass, and an
// Infeasible grow whose Sandbox is gone is not suspended again each pass.
// The controls are the first pass, which asks each once.
func TestAGrowThatCannotLandIsNotAskedAgain(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(*fakeCluster)
		count func(*fakeCluster) int
	}{
		"grow refused": {func(f *fakeCluster) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.refuse = true
		}, func(f *fakeCluster) int { return f.asked }},
		// The grow was asked and taken, and kubelet answers it Infeasible.
		"sandbox gone": {func(f *fakeCluster) {
			f.kubelet("team-a/ws-1", corev1.PodReasonInfeasible)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sandboxGone = true
			f.pods["team-a/ws-1"].Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
		}, func(f *fakeCluster) int { return f.suspends }},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
			srv, _, _, shim := newNodeAPIWith(t, cluster)
			d := NewDiskSleeper(shim, DiskSleeperOptions{Reserve: 1 << 40, SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
			_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
			require.NoError(t, err)
			d.pass(t.Context())
			require.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the setup: the Pod's request is shrunk")
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)

			c.set(cluster)
			d.pass(t.Context())
			cluster.mu.Lock()
			first := c.count(cluster)
			cluster.mu.Unlock()
			require.Positive(t, first, "the control: the first pass asks")
			d.pass(t.Context())
			d.pass(t.Context())
			cluster.mu.Lock()
			defer cluster.mu.Unlock()
			assert.Equal(t, first, c.count(cluster), "later passes do not ask again")
		})
	}
}

// A grow refused once is asked again after the VM's next wake, and lands
// when the API server takes it. The setup checks the refusal was recorded
// and the grow not asked again before that wake.
func TestARefusedGrowIsAskedAgainAfterTheNextWake(t *testing.T) {
	cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
	srv, _, _, shim := newNodeAPIWith(t, cluster)
	d := NewDiskSleeper(shim, DiskSleeperOptions{Reserve: 1 << 40, SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())
	toDiskAndBack := func() {
		require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
		_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
		require.NoError(t, err)
		d.pass(t.Context())
		require.Equal(t, "16Mi", cluster.request("team-a/ws-1"))
		require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	}
	toDiskAndBack()
	cluster.mu.Lock()
	cluster.refuse = true
	cluster.mu.Unlock()
	d.pass(t.Context())
	d.pass(t.Context())
	require.NotEmpty(t, record(t, shim, "pod-1").Memory.Refused, "the setup: the grow is refused and recorded")
	require.Equal(t, "16Mi", cluster.request("team-a/ws-1"))

	cluster.mu.Lock()
	cluster.refuse = false
	cluster.mu.Unlock()
	d.pass(t.Context())
	require.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the setup: before the next wake the grow is not asked")
	toDiskAndBack()
	d.pass(t.Context())
	assert.Equal(t, "1Gi", cluster.request("team-a/ws-1"), "the grow is asked again after the wake")
}

// A VM that goes back to the disk after its grow was taken, before kubelet
// held it, has its Pod's request shrunk again: the Pod's spec asks for the
// memory before the shrink, which no VM uses. A VM back on the disk before
// its grow was asked keeps the shrunk request, and nothing is asked again.
func TestAGrowCutShortByTheDiskIsShrunkAgain(t *testing.T) {
	for name, c := range map[string]struct {
		grow      bool
		wantAsked int
	}{
		"grow taken":     {grow: true, wantAsked: 3},
		"grow not asked": {grow: false, wantAsked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})
			srv, _, _, shim := newNodeAPIWith(t, cluster)
			d := NewDiskSleeper(shim, DiskSleeperOptions{Reserve: 1 << 40, SleepRequest: resource.MustParse("16Mi"), Pods: cluster, Resizer: cluster, Interval: time.Hour}, testLog())
			toDisk := func() {
				require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
				_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
				require.NoError(t, err)
				d.pass(t.Context())
			}
			toDisk()
			require.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the setup: the request is shrunk on the disk")
			cluster.kubelet("team-a/ws-1", "")
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
			if c.grow {
				d.pass(t.Context())
				require.Equal(t, "1Gi", cluster.request("team-a/ws-1"), "the setup: the grow is taken")
				require.True(t, record(t, shim, "pod-1").Memory.Grown, "the setup: the grow is recorded")
			}

			toDisk()
			assert.Equal(t, "16Mi", cluster.request("team-a/ws-1"), "the request on the disk is the shrunk one")
			mem := record(t, shim, "pod-1").Memory
			require.NotNil(t, mem)
			assert.True(t, mem.Shrunk)
			assert.Equal(t, map[string]string{"ws": "1Gi"}, mem.Requests, "the request before the shrink is still the one a wake grows back to")
			cluster.mu.Lock()
			asked := cluster.asked
			cluster.mu.Unlock()
			assert.Equal(t, c.wantAsked, asked)
		})
	}
}

// A VM in a VMM the node no longer restores with stays in memory, however long
// it is idle or short the wake reserve, and is logged once; the control is the
// same VM in the node's VMM. A SandboxSnapshot asked for of it is still taken.
func TestAVMOfAReplacedVMMStaysInMemory(t *testing.T) {
	for _, tc := range []struct {
		name, vmm string
		stays     bool
	}{{"another VMM", "1", true}, {"the node's VMM", fakeVMM, false}, {"a micad that does not say", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
			clock := newTestClock()
			shim.sleep.now = clock.now
			var log bytes.Buffer
			d := NewDiskSleeper(shim, DiskSleeperOptions{After: time.Minute, Interval: time.Hour}, slog.New(slog.NewTextHandler(&log, nil)))
			require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
			rt.runIn("pod-1", tc.vmm)
			clock.advance(time.Hour)
			d.pass(t.Context())
			d.pass(t.Context())
			assert.Equal(t, tc.stays, rt.exists("pod-1"))
			if !tc.stays {
				assert.Empty(t, log.String())
				return
			}
			assert.Empty(t, rt.heldSnapshots(), "nothing is written for a VM that stays")
			assert.Equal(t, 1, strings.Count(log.String(), "is not moved to the node's disk"), log.String())
			assert.Contains(t, log.String(), "it runs in firecracker 1 and the node restores a snapshot of 2 alone")

			_, err := shim.snapshotSandbox(t.Context(), ws1, "asked")
			require.NoError(t, err, "a snapshot someone asks for is not held back")
			assert.Len(t, rt.heldSnapshots(), 1)
		})
	}
}

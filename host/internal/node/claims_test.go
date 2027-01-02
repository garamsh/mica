package node

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeClaims are the claims of the namespace team-a by name.
type fakeClaims map[string]Claim

func (f fakeClaims) PersistentVolumeClaim(_ context.Context, namespace, name string) (Claim, error) {
	c, ok := f[name]
	if !ok || namespace != "team-a" {
		return Claim{}, ErrClaimNotFound
	}
	return c, nil
}

const testClaimBytes = 2 << 30

func testClaim() Claim {
	return Claim{VolumeName: "pvc-1", AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeMode: corev1.PersistentVolumeFilesystem, Capacity: testClaimBytes}
}

func claimSource(name string) corev1.VolumeSource {
	return corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}
}

// withClaim has the Pod mount the claim data in its first container.
func withClaim(pod *Pod) *Pod {
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "work", VolumeSource: claimSource("data")})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "work", MountPath: "/workspace"})
	return pod
}

// mountFor makes the directory a CSI volume of the Pod is mounted at, below
// the node's root as the node agent sees it, and answers its path on the node.
func mountFor(t *testing.T, root, uid string) string {
	t.Helper()
	at := "/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/mount"
	require.NoError(t, os.MkdirAll(filepath.Join(root, at), 0o750))
	return at
}

func TestAPodsClaimIsAVolumeOfItsMachine(t *testing.T) {
	for name, dir := range map[string]string{
		"a CSI volume":   "kubernetes.io~csi/pvc-1/mount",
		"a local volume": "kubernetes.io~local-volume/pvc-1",
	} {
		t.Run(name, func(t *testing.T) {
			pod := withClaim(fourContainerPod())
			group := int64(2000)
			pod.Spec.SecurityContext = &corev1.PodSecurityContext{FSGroup: &group}
			pod.Spec.Containers[1].VolumeMounts = []corev1.VolumeMount{{Name: "work", MountPath: "/ro", SubPath: "src", ReadOnly: true}}
			rt, shim, api := podMachineFixture(t, pod)
			root, at := t.TempDir(), "/kubelet/pods/uid-1/volumes/"+dir
			require.NoError(t, os.MkdirAll(filepath.Join(root, at), 0o750))
			require.NoError(t, shim.SetClaims(fakeClaims{"data": testClaim()}, "/kubelet", root))

			require.NoError(t, createSandbox(t, api))
			created := rt.created["sb-1"]
			require.Len(t, created.GetPod().GetVolumes(), 1)
			want := &v1alpha2.Volume{Name: "work", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM, HostPath: at, SizeBytes: testClaimBytes, FsGroup: 2000}
			assert.True(t, proto.Equal(want, created.GetPod().GetVolumes()[0]), "%v", created.GetPod().GetVolumes()[0])
			assert.Equal(t, 4*DefaultMachineDefaults.RootDiskBytes, created.GetRootDiskBytes(), "four containers that state no ephemeral storage, and the claim is none of it")

			_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "sb-1"})
			require.NoError(t, err)
			createInPod(t, api, "c-worker", "worker")
			mounts := rt.ctrs["sb-1"][0].req.GetMounts()
			require.Len(t, mounts, 1)
			assert.True(t, proto.Equal(&v1alpha2.ContainerMount{Volume: "work", Path: "/ro", SubPath: "src", ReadOnly: true}, mounts[0]), "%v", mounts[0])
		})
	}
}

func TestAClaimTheVMDoesNotCarryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pod   func(*Pod)
		claim func(*Claim)
		want  string
	}{
		{name: "an ordinary claim is not"},
		{name: "ReadWriteOncePod is not", claim: func(c *Claim) { c.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod} }},
		{name: "read-only as a whole", pod: func(p *Pod) { p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = true }, want: `the volume "work" mounts its claim with persistentVolumeClaim.readOnly`},
		{name: "a block device", pod: func(p *Pod) {
			p.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "work", DevicePath: "/dev/data"}}
		}, want: `the container "ws" uses the claim volume "work" as a block device`},
		{name: "volumeMode Block", claim: func(c *Claim) { c.VolumeMode = corev1.PersistentVolumeBlock }, want: `the volume "work" is the claim data, of volumeMode Block`},
		{name: "ReadWriteMany beside ReadWriteOnce", claim: func(c *Claim) { c.AccessModes = append(c.AccessModes, corev1.ReadWriteMany) }, want: "with the access mode ReadWriteMany"},
		{name: "ReadOnlyMany", claim: func(c *Claim) { c.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany} }, want: "with the access mode ReadOnlyMany"},
		{name: "unbound", claim: func(c *Claim) { c.VolumeName = "" }, want: "bound to no volume"},
		{name: "no capacity", claim: func(c *Claim) { c.Capacity = 0 }, want: "states no storage capacity"},
		{name: "not mounted by the kubelet", claim: func(c *Claim) { c.VolumeName = "pv-hostpath" }, want: "as for a hostPath PersistentVolume"},
		{name: "a volume name that leaves the directory", claim: func(c *Claim) { c.VolumeName = "../pvc-1" }, want: "is not the name of a directory"},
		{name: "one claim as two volumes", pod: func(p *Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "again", VolumeSource: claimSource("data")})
			p.Spec.Containers[1].VolumeMounts = []corev1.VolumeMount{{Name: "again", MountPath: "/again"}}
		}, want: `the volumes "work" and "again" are one claim`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod, claim := withClaim(fourContainerPod()), testClaim()
			if tc.pod != nil {
				tc.pod(pod)
			}
			if tc.claim != nil {
				tc.claim(&claim)
			}
			rt, shim, api := podMachineFixture(t, pod)
			root := t.TempDir()
			mountFor(t, root, "uid-1")
			require.NoError(t, shim.SetClaims(fakeClaims{"data": claim}, "/kubelet", root))
			err := createSandbox(t, api)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.NotContains(t, rt.created, "sb-1")
		})
	}
}

// A claim the API server does not answer for is asked again, not refused.
func TestAClaimThatCannotBeReadIsAskedAgain(t *testing.T) {
	_, shim, api := podMachineFixture(t, withClaim(fourContainerPod()))
	require.NoError(t, shim.SetClaims(fakeClaims{}, "/kubelet", t.TempDir()))
	assert.Equal(t, codes.Unavailable, status.Code(createSandbox(t, api)))
}

func TestAClaimNeedsTheReleaseThatAddedIt(t *testing.T) {
	rt, shim, api := podMachineFixture(t, withClaim(fourContainerPod()))
	root := t.TempDir()
	mountFor(t, root, "uid-1")
	require.NoError(t, shim.SetClaims(fakeClaims{"data": testClaim()}, "/kubelet", root))
	rt.set(func() { rt.release = claimRelease - 1 })
	err := createSandbox(t, api)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	rt.set(func() { rt.release = claimRelease })
	require.NoError(t, createSandbox(t, api))
}

// claimFixture is the suspend fixture whose Pod mounts the claim data.
type claimFixture struct {
	*suspendFixture
	claims fakeClaims
	root   string
}

func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()
	rt := newFakeRuntime()
	f := &claimFixture{claims: fakeClaims{"data": testClaim()}, root: t.TempDir()}
	f.suspendFixture = suspendFixtureOf(t, rt, withClaim(podWithMemory("uid-1", "1Gi")), func(shim *Shim) {
		mountFor(t, f.root, "uid-1")
		require.NoError(t, shim.SetClaims(f.claims, "/kubelet", f.root))
	})
	return f
}

// nextPod has the API server hold the Sandbox's next Pod, of uid-2, with the
// claim mounted for it, and answers where.
func (f *claimFixture) nextPod(t *testing.T) string {
	t.Helper()
	f.cluster.mu.Lock()
	defer f.cluster.mu.Unlock()
	f.cluster.pods["team-a/ws-1"] = withClaim(podWithMemory("uid-2", "1Gi"))
	return mountFor(t, f.root, "uid-2")
}

// uidSpec is testSpec of the Pod of uid.
func uidSpec(uid string) []byte {
	return []byte(strings.Replace(testSpec, `"uid-1"`, `"`+uid+`"`, 1))
}

// startNext starts the Sandbox's next Pod as pod-2.
func (f *claimFixture) startNext(t *testing.T) {
	t.Helper()
	f.sandbox().OperatingMode = "Running"
	spec := uidSpec("uid-2")
	_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
	require.NoError(t, err)
	_, err = f.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-2"})
	require.NoError(t, err)
}

// The VM of a Suspended Sandbox with a claim is paused, snapshotted and ended
// without running again, and the next Pod's is restored with the claim where
// the kubelet mounted it for that Pod.
func TestASuspendedVMWithAClaimDoesNotRunAfterItsSnapshot(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))

	calls := f.rt.callsMade()
	pause, snap, stop := indexOf(calls, "PauseMachine pod-1"), indexOf(calls, "SnapshotMachine pod-1"), indexOf(calls, "StopMachine pod-1")
	require.GreaterOrEqual(t, pause, 0, "%v", calls)
	assert.Less(t, pause, snap, "%v", calls)
	assert.Less(t, snap, stop, "%v", calls)
	assert.Empty(t, callsWith(f.rt, "ResumeMachine"), "what it would write outdates the snapshot")
	assert.Empty(t, callsWith(f.rt, "StopContainer"), "its containers are not signalled")
	assert.Zero(t, f.rt.graces["pod-1"])

	at := f.nextPod(t)
	f.startNext(t)
	restore := f.rt.restores["pod-2"]
	require.NotNil(t, restore, "%v", f.rt.callsMade())
	require.Len(t, restore.GetClaims(), 1)
	assert.True(t, proto.Equal(&v1alpha2.ClaimPath{Volume: "work", HostPath: at}, restore.GetClaims()[0]), "%v", restore.GetClaims())
	assert.NotContains(t, f.rt.created, "pod-2")
}

// An exec a suspend cuts off while its reader takes none of its output is
// answered 137 to containerd.
func TestAnExecASuspendCutsOffWithItsOutputHeldBackEnds137(t *testing.T) {
	f := newClaimFixture(t)
	fifo, r := openReader(t)
	id := startExec(t, f.client, f.shim, fifo)
	awaitRelay(t, r)
	// The command still runs: the suspend's stop of the VM is what ends it.
	f.rt.mu.Lock()
	f.rt.execs[id].output = bytes.Repeat([]byte("x"), 1<<20)
	f.rt.mu.Unlock()
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended

	// The container's Kill, as the kubelet's of a Suspended Sandbox's Pod.
	_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.NoError(t, err)
	require.Contains(t, f.rt.callsMade(), "StopMachine pod-1", "the setup: the suspend stopped the VM")
	blocked(t, r)
	assert.Equal(t, uint32(exitCutShort), waitFor(t, f.client, "ctr-1", "e1").GetExit().GetStatus())
}

// Each Kill of the Pod after the one that kept the VM finds it ended: no wake
// runs it and no second snapshot replaces the first.
func TestAVMEndedAtItsSuspendIsNotWoken(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.NoError(t, err)

	target, _ := f.shim.vmOf(ws1)
	require.NotNil(t, target)
	_, err = wakeVM(t.Context(), target)
	require.ErrorIs(t, err, errNotAwake)
	assert.False(t, f.shim.recs.Containers["pod-1"].Proc.Status == statusStopped, "the watch does not take the VM's end for the sandbox's")
	_, err = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, f.client, "pod-1", "")
	assert.Len(t, callsWith(f.rt, "SnapshotMachine"), 1)
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

// A VM woken between its snapshot and its end has written since: the snapshot
// is given up and the VM is not killed under it.
func TestAVMWokenAfterItsSnapshotIsNotEnded(t *testing.T) {
	f := newClaimFixture(t)
	err := f.shim.endSuspended(t.Context(), "pod-1")
	require.ErrorIs(t, err, errRanOn)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"))
	f.rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	require.NoError(t, f.shim.endSuspended(t.Context(), "pod-1"))
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED, f.rt.state("pod-1"))
}

// A suspend that fails leaves the VM running, and one whose attempts are used
// up ends it by the stop that writes the claim out.
func TestAFailedSuspendWithAClaimEndsByTheStopThatWritesOut(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })
	for range maxSuspendAttempts - 1 {
		require.Error(t, f.endPod(t, "pod-1", "ctr-1"))
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-1"), "it runs on")
	}
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	assert.Len(t, callsWith(f.rt, "SignalExec entrypoint"), 1, "its container is asked to end")
	assert.Equal(t, StopGrace, f.rt.graces["pod-1"], "and the guest has the time to write out")
	assert.NotContains(t, f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
}

// The API server may not answer for as long as the cleanup may take, so the VM
// runs on before the snapshot is taken off the Sandbox.
func TestAVMWithAClaimRunsOnBeforeItsSuspendIsCleanedUp(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.api.termsErr = errors.New("the API server is away")
	require.Error(t, f.endPod(t, "pod-1", "ctr-1"))
	calls := f.rt.callsMade()
	wake, drop := indexOf(calls, "ResumeMachine pod-1"), indexOf(calls, "DeleteSnapshot suspend-pod-1")
	require.GreaterOrEqual(t, wake, 0, "%v", calls)
	require.GreaterOrEqual(t, drop, 0, "%v", calls)
	assert.Less(t, wake, drop, "%v", calls)
}

// containerd stops every sandbox with SIGKILL.
func TestASandboxWithAClaimIsGivenTimeToWriteItOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claim  bool
		paused bool
		want   time.Duration
	}{
		{"with a claim", true, false, StopGrace},
		{"with a claim, paused and so written out", true, true, 0},
		{"with none", false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *suspendFixture
			if tc.claim {
				f = newClaimFixture(t).suspendFixture
			} else {
				f = newSuspendFixture(t)
			}
			if tc.paused {
				f.rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
			}
			_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
			require.NoError(t, err)
			waitFor(t, f.client, "pod-1", "")
			f.rt.mu.Lock()
			defer f.rt.mu.Unlock()
			assert.Equal(t, tc.want, f.rt.graces["pod-1"])
		})
	}
}

// micad refuses a snapshot whose claim another VM wrote to: the Pod boots with
// the claim, and an event on it says why.
func TestAPodBootsColdWhenItsClaimChangedSinceTheSuspend(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	at := f.nextPod(t)
	f.rt.set(func() { f.rt.restoreErr = v1alpha2.NewStaleVolume("the disk has changed since the snapshot", "work") })

	f.startNext(t)
	created := f.rt.created["pod-2"]
	require.NotNil(t, created, "%v", f.rt.callsMade())
	assert.Equal(t, at, created.GetPod().GetVolumes()[0].GetHostPath())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-2"))
	assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1", "the snapshot is of no more use")
	require.Len(t, f.api.podEvents, 1)
	assert.Equal(t, ReasonSuspendSnapshotDiscarded, f.api.podEvents[0].reason)
	assert.Contains(t, f.api.podEvents[0].message, `the claim of volume "work"`)
	assert.True(t, f.api.podEvents[0].warning)

	// The VM booted instead keeps the digest of the podTemplate it was made
	// from, for its own suspend's annotation.
	_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "ctr-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: uidSpec("uid-2")})
	require.NoError(t, err)
	_, err = f.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-2", "ctr-2"))
	named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
	require.NoError(t, err)
	require.Equal(t, "suspend-pod-2", named.SnapshotID, "the setup: the second suspend")
	assert.Equal(t, madeFrom, named.TemplateDigest)
}

// Any other refusal of a restore is the start's failure, as without a claim.
func TestARestoreRefusedForAnotherReasonDoesNotBoot(t *testing.T) {
	f := newClaimFixture(t)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	f.nextPod(t)
	f.sandbox().OperatingMode = "Running"
	f.rt.set(func() { f.rt.restoreErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "no memory") })
	_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: uidSpec("uid-2")})
	require.NoError(t, err)
	_, err = f.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-2"})
	require.Error(t, err)
	assert.NotContains(t, f.rt.created, "pod-2")
	assert.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
}

func TestAPodWhoseClaimsAreNotTheSnapshotsBootsCold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*claimFixture)
		want   string
	}{
		{"the claim has grown", func(f *claimFixture) {
			c := testClaim()
			c.Capacity *= 2
			f.claims["data"] = c
		}, `the claim of volume "work" has grown`},
		{"the Pod mounts none", func(f *claimFixture) { f.cluster.pods["team-a/ws-1"] = podWithMemory("uid-2", "1Gi") }, "it was taken with the claim volumes [work], and the Pod has []"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
			require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
			f.nextPod(t)
			tc.change(f)
			f.startNext(t)
			assert.Contains(t, f.rt.created, "pod-2")
			assert.NotContains(t, f.rt.restores, "pod-2")
			require.Len(t, f.api.podEvents, 1)
			assert.Contains(t, f.api.podEvents[0].message, tc.want)
		})
	}
}

// A VM with a claim asleep on the node's disk is the same Pod's: its wake
// names the claim where it was.
func TestAWakeFromTheDiskKeepsTheClaim(t *testing.T) {
	f := newClaimFixture(t)
	f.rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	_, err := f.shim.sleepToDisk(t.Context(), "pod-1", "asked")
	require.NoError(t, err)
	target, _ := f.shim.vmOf(ws1)
	m, err := wakeVM(t.Context(), target)
	require.NoError(t, err)
	restore := f.rt.restores[m.GetId()]
	require.NotNil(t, restore)
	require.Len(t, restore.GetClaims(), 1)
	assert.Equal(t, "/kubelet/pods/uid-1/volumes/kubernetes.io~csi/pvc-1/mount", restore.GetClaims()[0].GetHostPath())
}

func TestASandboxWithAClaimHasNoSandboxSnapshot(t *testing.T) {
	f := newSnapshotFixture(t, sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	f.shim.update("pod-1", func(c *container) { c.Claims = []heldClaim{{Volume: "work", HostPath: "/c", Capacity: 1}} })
	require.NoError(t, f.sn.pass(t.Context()))
	ready := readyOf(f.snapshots.get(t, "team-a", "snap"))
	require.NotNil(t, ready)
	assert.Equal(t, workspaceapi.ReasonClaimMounted, ready.Reason)
	assert.Contains(t, ready.Message, `"work"`)
	assert.Empty(t, callsWith(f.rt, "SnapshotMachine"))
}

// restoresFrom answers one snapshot for every Sandbox.
type restoresFrom snapshotRef

func (r restoresFrom) snapshotToRestore(context.Context, nodeapi.Sandbox, string, map[string]string, *declaration) (*snapshotRef, error) {
	ref := snapshotRef(r)
	return &ref, nil
}

func TestAPodWithAClaimIsNotRestoredFromASandboxSnapshot(t *testing.T) {
	for _, claims := range [][]heldClaim{nil, {{Volume: "work", HostPath: "/c", Capacity: 1}}} {
		_, shim, _ := podMachineFixture(t, fourContainerPod())
		shim.restores = restoresFrom{ID: "snap"}
		from, err := shim.restoredSnapshot(t.Context(), &container{Pod: pod{Namespace: "team-a", Name: "ws-1", UID: "uid-1"}, Claims: claims}, nil)
		if claims == nil {
			require.NoError(t, err)
			assert.Equal(t, "snap", from.ID)
			continue
		}
		assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	}
}

// unreadTemplates answers every SandboxTemplate with its error.
type unreadTemplates struct{ err error }

func (u unreadTemplates) SandboxTemplate(context.Context, string, string) (TemplateObject, error) {
	return TemplateObject{}, u.err
}

// A template's VM would write to the claim of every Pod restored from it.
func TestAPodWithAClaimHasNoTemplate(t *testing.T) {
	_, shim, _ := podMachineFixture(t, fourContainerPod())
	read := errors.New("the template was looked for")
	shim.templates = NewTemplates(shim, &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		ws1: {ResourceVersion: "1", Annotations: map[string]string{annotationTemplateRef: "base"}},
	}}, unreadTemplates{err: read}, TemplateOptions{}, testLog())
	c := &container{ID: "sb-1", Handler: testHandler, Pod: pod{Namespace: "team-a", Name: "ws-1", UID: "uid-1"}}
	plan := &podPlan{spec: &fourContainerPod().Spec}
	_, err := shim.templateStartFor(t.Context(), c, plan)
	require.ErrorIs(t, err, read, "the control: a Pod with no claim asks for its template")
	plan.claims = []heldClaim{{Volume: "work"}}
	from, err := shim.templateStartFor(t.Context(), c, plan)
	require.NoError(t, err)
	assert.Nil(t, from)
}

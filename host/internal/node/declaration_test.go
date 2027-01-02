package node

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// apiPod is a Pod of one template as the API server returns it: with its
// defaulted fields, the node it is bound to and the service account token
// volume, whose name is this Pod's alone.
func apiPod(uid, node, token string) *Pod {
	image := "registry.example/ws/base@" + testDigest
	mounts := []corev1.VolumeMount{
		{Name: "scratch", MountPath: "/scratch"},
		{Name: token, ReadOnly: true, MountPath: tokenMountPath},
	}
	size := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi")}
	mode := int32(420)
	return &Pod{UID: uid, Spec: corev1.PodSpec{
		NodeName: node, DNSPolicy: corev1.DNSClusterFirst, RestartPolicy: corev1.RestartPolicyAlways,
		SecurityContext: &corev1.PodSecurityContext{},
		InitContainers: []corev1.Container{{
			Name: "setup", Image: image, Command: []string{"true"}, TerminationMessagePath: "/dev/termination-log",
			Resources: corev1.ResourceRequirements{Limits: size.DeepCopy(), Requests: size.DeepCopy()}, VolumeMounts: mounts,
		}},
		Containers: []corev1.Container{{
			Name: "ws", Image: image, Command: []string{"/bin/agent"}, Args: []string{"--serve"}, WorkingDir: "/work",
			Env: []corev1.EnvVar{
				{Name: "TOKEN", Value: "s3cret"},
				{Name: "POD", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}}},
				{Name: "IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.podIP"}}},
			},
			Resources:       corev1.ResourceRequirements{Limits: size.DeepCopy(), Requests: size.DeepCopy()},
			ImagePullPolicy: corev1.PullIfNotPresent, TerminationMessagePath: "/dev/termination-log", TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			VolumeMounts: mounts,
		}},
		Volumes: []corev1.Volume{
			{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: token, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{DefaultMode: &mode, Sources: []corev1.VolumeProjection{
				{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
			}}}},
		},
	}, Status: corev1.PodStatus{PodIP: "10.0.0." + uid[len(uid)-1:]}}
}

// restoreNext suspends the Sandbox whose Pod is apiPod, lets between change
// the suspend's record, and starts the next Pod as next.
func restoreNext(t *testing.T, next *Pod, between func(*suspendFixture)) *suspendFixture {
	t.Helper()
	f := suspendFixtureOf(t, newFakeRuntime(), apiPod("uid-1", "", "kube-api-access-abcde"), func(*Shim) {})
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
	require.Contains(t, f.rt.heldSnapshots(), "suspend-pod-1")
	if between != nil {
		between(f)
	}
	f.sandbox().OperatingMode = "Running"
	f.startPodOf(t, "pod-2", "ctr-2", "uid-2", next)
	return f
}

// startPodOf has the API server hold next, of uid, and starts it.
func (f *suspendFixture) startPodOf(t *testing.T, sandbox, id, uid string, next *Pod) {
	t.Helper()
	f.cluster.mu.Lock()
	f.cluster.pods["team-a/ws-1"] = next
	f.cluster.mu.Unlock()
	for _, c := range []struct {
		id   string
		kind v1alpha1.ContainerKind
	}{{sandbox, v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX}, {id, v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER}} {
		_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: c.id, SandboxId: sandbox, Kind: c.kind, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: uidSpec(uid)})
		require.NoError(t, err)
		_, err = f.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: c.id})
		require.NoError(t, err)
	}
}

func requireRestored(t *testing.T, f *suspendFixture) {
	t.Helper()
	assert.NotNil(t, f.rt.restores["pod-2"], "restored: %v", f.api.podEvents)
	assert.NotContains(t, f.rt.created, "pod-2")
	assert.Empty(t, f.api.podEvents)
}

// What differs between two Pods of one unchanged template keeps the memory.
func TestASuspendSnapshotIsRestoredIntoAnotherPodOfTheSameTemplate(t *testing.T) {
	next := apiPod("uid-2", testNode, "kube-api-access-zyxwv")
	next.Annotations = map[string]string{"example.com/revision": "2"}
	next.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: suspendpin.PinTerms([]corev1.NodeSelectorTerm{userTerm}, testNode),
	}}}
	for i := range next.Spec.Containers {
		next.Spec.Containers[i].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("16Mi")
		next.Spec.Containers[i].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2048Mi")
	}

	requireRestored(t, restoreNext(t, next, nil))
}

// A Pod that declares other limits, programs or volumes boots, and its event
// names what differs but no value of the environment.
func TestASuspendSnapshotOfOtherDeclarationsIsDiscarded(t *testing.T) {
	const programs = "container ws: its command, arguments, working directory, environment, security context, volume mounts or restart policy changed"
	const pod = "the Pod: its security context, process namespace sharing or volumes changed"
	ws := func(change func(*corev1.Container)) func(*corev1.PodSpec) {
		return func(s *corev1.PodSpec) { change(&s.Containers[0]) }
	}
	user := int64(2000)
	always, share := corev1.ContainerRestartPolicyAlways, true
	for name, tc := range map[string]struct {
		change func(*corev1.PodSpec)
		want   string
	}{
		"CPU limit":       {ws(func(c *corev1.Container) { c.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("2") }), "container ws: cpu 1, now 2"},
		"memory limit":    {ws(func(c *corev1.Container) { c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi") }), "container ws: memory 2Gi, now 3Gi"},
		"limit taken off": {ws(func(c *corev1.Container) { delete(c.Resources.Limits, corev1.ResourceMemory) }), "container ws: memory 2Gi, now unlimited"},
		"init container's limit": {func(s *corev1.PodSpec) {
			s.InitContainers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("500m")
		}, "container setup: cpu 1, now 500m"},
		"the Pod's own limit": {func(s *corev1.PodSpec) {
			s.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}}
		}, "the Pod: memory unlimited, now 4Gi"},
		"another container": {func(s *corev1.PodSpec) {
			s.Containers = append(s.Containers, corev1.Container{Name: "side", Image: s.Containers[0].Image})
		}, "it was taken with the containers [setup, ws], and the Pod has [setup, side, ws]"},
		"command":           {ws(func(c *corev1.Container) { c.Command = []string{"/bin/other"} }), programs},
		"arguments":         {ws(func(c *corev1.Container) { c.Args = nil }), programs},
		"working directory": {ws(func(c *corev1.Container) { c.WorkingDir = "/tmp" }), programs},
		"environment value": {ws(func(c *corev1.Container) { c.Env[0].Value = "0ther" }), programs},
		"field reference":   {ws(func(c *corev1.Container) { c.Env[1].ValueFrom.FieldRef.FieldPath = "metadata.uid" }), programs},
		"environment source": {ws(func(c *corev1.Container) {
			c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}}}
		}), programs},
		"user and group": {ws(func(c *corev1.Container) {
			c.SecurityContext = &corev1.SecurityContext{RunAsUser: &user, RunAsGroup: &user}
		}), programs},
		"volume mount":                    {ws(func(c *corev1.Container) { c.VolumeMounts[0].MountPath = "/elsewhere" }), programs},
		"init container's restart policy": {func(s *corev1.PodSpec) { s.InitContainers[0].RestartPolicy = &always }, "container setup: its command"},
		"process namespace sharing":       {func(s *corev1.PodSpec) { s.ShareProcessNamespace = &share }, pod},
		"the Pod's security context":      {func(s *corev1.PodSpec) { s.SecurityContext.FSGroup = &user }, pod},
		"volume":                          {func(s *corev1.PodSpec) { s.Volumes[0].EmptyDir.Medium = corev1.StorageMediumMemory }, pod},
	} {
		t.Run(name, func(t *testing.T) {
			next := apiPod("uid-2", testNode, "kube-api-access-zyxwv")
			tc.change(&next.Spec)

			f := restoreNext(t, next, nil)

			assert.Nil(t, f.rt.restores["pod-2"])
			assert.Contains(t, f.rt.created, "pod-2", "booted")
			assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
			assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, f.rt.state("pod-2"))
			require.Len(t, f.api.podEvents, 1)
			ev := f.api.podEvents[0]
			assert.Equal(t, ReasonSuspendSnapshotDiscarded, ev.reason)
			assert.Contains(t, ev.message, tc.want)
			for _, value := range []string{"s3cret", "0ther"} {
				assert.NotContains(t, ev.message, value)
			}
		})
	}
}

// A discarded suspend snapshot leaves the Pod to boot, at each try, and not to
// restore the older SandboxSnapshot its Sandbox was created from.
func TestADiscardedSuspendSnapshotIsNotReplacedByTheSandboxSnapshot(t *testing.T) {
	for name, change := range map[string]func(*corev1.Container){
		"environment": func(c *corev1.Container) { c.Env[0].Value = "0ther" },
		"limits":      func(c *corev1.Container) { c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi") },
	} {
		t.Run(name, func(t *testing.T) {
			f := suspendFixtureOf(t, newFakeRuntime(), apiPod("uid-1", "", "kube-api-access-abcde"), func(*Shim) {})
			f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
			require.NoError(t, f.endPod(t, "pod-1", "ctr-1"))
			f.sandbox().OperatingMode = "Running"
			f.shim.restores = restoresFrom{ID: "older"}
			named, err := workspaceapi.ParseSuspendSnapshot(f.sandbox().Annotations[workspaceapi.AnnotationSuspendSnapshot])
			require.NoError(t, err)
			next := apiPod("uid-2", testNode, "kube-api-access-zyxwv")
			change(&next.Spec.Containers[0])
			start := func() *snapshotRef {
				declared, err := declarationOf(next.Spec)
				require.NoError(t, err)
				c := &container{Pod: pod{Namespace: "team-a", Name: "ws-1", UID: "uid-2"}, Handler: testHandler, Declared: declared}
				from, err := f.shim.restoredSnapshot(t.Context(), c, named.Images)
				require.NoError(t, err)
				return from
			}

			assert.Nil(t, start(), "discarded")
			assert.NotContains(t, f.rt.heldSnapshots(), "suspend-pod-1")
			assert.Nil(t, start(), "tried again, with the record gone")
			delete(f.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
			assert.Equal(t, &snapshotRef{ID: "older"}, start(), "the control: without the annotation")
		})
	}
}

// A record an earlier release wrote declares nothing, and its memory is kept.
func TestASuspendRecordWithoutADeclarationIsRestored(t *testing.T) {
	next := apiPod("uid-2", testNode, "kube-api-access-zyxwv")
	next.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi")

	f := restoreNext(t, next, func(f *suspendFixture) {
		f.shim.mu.Lock()
		defer f.shim.mu.Unlock()
		f.shim.recs.Suspended[suspendKey(ws1)].Declared = nil
	})

	requireRestored(t, f)
	// The VM's limits are not known, then or after it is suspended again.
	assert.Nil(t, snapshotOf(t, f).Status.Limits)
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	require.NoError(t, f.endPod(t, "pod-2", "ctr-2"))
	f.sandbox().OperatingMode = "Running"
	third := apiPod("uid-3", testNode, "kube-api-access-qwert")
	third.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi")
	f.startPodOf(t, "pod-3", "ctr-3", "uid-3", third)
	require.NotNil(t, f.rt.restores["pod-3"], "restored: %v", f.api.podEvents)
	assert.Nil(t, snapshotOf(t, f).Status.Limits)
}

// snapshotOf takes a SandboxSnapshot of the fixture's Sandbox.
func snapshotOf(t *testing.T, f *suspendFixture) *workspaceapi.SandboxSnapshot {
	t.Helper()
	snapshots := newFakeSnapshots(sandboxSnapshot("team-a", "snap", "ws-1", "u1"))
	require.NoError(t, NewSnapshotter(f.shim, snapshots, f.api.fakeSandboxes, f.cluster, testNode, 0, testLog()).pass(t.Context()))
	snap := snapshots.get(t, "team-a", "snap")
	require.True(t, snap.Ready(), "the setup: %v", snap.Status.Conditions)
	return snap
}

// The records on the node's disk hold the environment by digest alone.
func TestASuspendRecordHoldsNoValueOfTheEnvironment(t *testing.T) {
	d, err := declarationOf(apiPod("uid-1", "", "kube-api-access-abcde").Spec)
	require.NoError(t, err)
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "s3cret")
}

// A suspend that gave up lost what the VM did since the Sandbox's
// SandboxSnapshot, so no later Pod is restored from that one until the memory
// is kept again, as the event says.
func TestAfterASuspendGivesUpThePodIsNotRestoredFromTheSandboxSnapshot(t *testing.T) {
	f := newSuspendFixture(t)
	f.shim.restores = restoresFrom{ID: "older"}
	f.sandbox().OperatingMode = workspaceapi.OperatingModeSuspended
	f.rt.set(func() { f.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "disk full") })
	for range maxSuspendAttempts {
		_, _ = f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	}
	require.Contains(t, f.api.warnings, "ws-1 "+ReasonSuspendMemoryNotKept, "the setup: the suspend gave up")
	next := func() *snapshotRef {
		t.Helper()
		from, err := f.shim.restoredSnapshot(t.Context(), &container{Pod: pod{Namespace: ws1.Namespace, Name: ws1.Name, UID: "pod-uid-2"}, Handler: testHandler}, nil)
		require.NoError(t, err)
		return from
	}

	f.sp.pass(t.Context())
	assert.Nil(t, next(), "the next Pod boots")
	assert.Nil(t, next(), "and so does a retry of its create")

	f.sandbox().UID = "another"
	assert.NotNil(t, next(), "a Sandbox made anew under the name is restored from it")
	f.sp.pass(t.Context())
	assert.Empty(t, f.shim.recs.ColdBoots, "and a pass forgets the old one's")
}

// Only a suspend that keeps the memory ends the mark of one that gave up: a
// Pod that ends without being Suspended leaves it.
func TestOnlyAKeptMemoryForgetsThatASuspendGaveUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		kept bool
	}{
		{name: "the Pod ends, not Suspended", mode: "Running", kept: true},
		{name: "the memory is kept", mode: workspaceapi.OperatingModeSuspended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuspendFixture(t)
			f.shim.recs.ColdBoots = map[string]string{suspendKey(ws1): f.sandbox().UID}
			f.sandbox().OperatingMode = tc.mode
			_, err := f.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
			require.NoError(t, err)
			assert.Equal(t, tc.kept, f.shim.coldBoot(ws1, f.sandbox().UID))
		})
	}
}

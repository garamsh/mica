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
	f.cluster.pods["team-a/ws-1"] = next
	for _, c := range []struct {
		id   string
		kind v1alpha1.ContainerKind
	}{{"pod-2", v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX}, {"ctr-2", v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER}} {
		_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: c.id, SandboxId: "pod-2", Kind: c.kind, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: uidSpec("uid-2")})
		require.NoError(t, err)
		_, err = f.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: c.id})
		require.NoError(t, err)
	}
	return f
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
		NodeSelectorTerms: pinTerms([]corev1.NodeSelectorTerm{userTerm}, testNode),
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
	const programs = "container ws: its command, arguments, working directory, environment, security context or volume mounts changed"
	const pod = "the Pod: its security context or volumes changed"
	ws := func(change func(*corev1.Container)) func(*corev1.PodSpec) {
		return func(s *corev1.PodSpec) { change(&s.Containers[0]) }
	}
	user := int64(2000)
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
		"volume mount":               {ws(func(c *corev1.Container) { c.VolumeMounts[0].MountPath = "/elsewhere" }), programs},
		"the Pod's security context": {func(s *corev1.PodSpec) { s.SecurityContext.FSGroup = &user }, pod},
		"volume":                     {func(s *corev1.PodSpec) { s.Volumes[0].EmptyDir.Medium = corev1.StorageMediumMemory }, pod},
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

// A record an earlier release wrote declares nothing, and its memory is kept.
func TestASuspendRecordWithoutADeclarationIsRestored(t *testing.T) {
	next := apiPod("uid-2", testNode, "kube-api-access-zyxwv")
	next.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi")

	requireRestored(t, restoreNext(t, next, func(f *suspendFixture) {
		f.shim.mu.Lock()
		defer f.shim.mu.Unlock()
		f.shim.recs.Suspended[suspendKey(ws1)].Declared = nil
	}))
}

// The records on the node's disk hold the environment by digest alone.
func TestASuspendRecordHoldsNoValueOfTheEnvironment(t *testing.T) {
	d, err := declarationOf(apiPod("uid-1", "", "kube-api-access-abcde").Spec)
	require.NoError(t, err)
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "s3cret")
}

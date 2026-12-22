package node

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// sizeDefaults are defaults no Pod of these tests states, so a figure taken
// from them is told apart from one read.
var sizeDefaults = MachineDefaults{VCPUs: 3, MemoryBytes: 768 << 20, RootDiskBytes: 8 << 30}

// sizedPods holds the test Pod whose container ws states a CPU limit of 1, a
// memory limit of 1Gi and the given ephemeral storage.
func sizedPods(limit, request string) *fakePods {
	ws := corev1.Container{Name: "ws", Image: "registry.example/ws/base:1@" + testDigest, Resources: corev1.ResourceRequirements{
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
		Requests: corev1.ResourceList{},
	}}
	if limit != "" {
		ws.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse(limit)
	}
	if request != "" {
		ws.Resources.Requests[corev1.ResourceEphemeralStorage] = resource.MustParse(request)
	}
	return &fakePods{pods: map[string]Pod{"team-a/ws-1": {UID: "uid-1", Spec: corev1.PodSpec{Containers: []corev1.Container{ws}}}}}
}

// createSized creates the test Pod's sandbox on a Shim sized by defaults and
// pods, and answers the create's error and the runtime the VM was made in.
func createSized(t *testing.T, pods PodReader, mutate func(*Pod)) (error, *fakeRuntime) {
	t.Helper()
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, shim.SetMachineSizing(sizeDefaults, pods))
	if fake, ok := pods.(*fakePods); ok && mutate != nil {
		pod := fake.pods["team-a/ws-1"]
		mutate(&pod)
		fake.pods["team-a/ws-1"] = pod
	}
	_, err := shim.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	return err, rt
}

// The Pod's VM is sized by the Pod limit rule: the CPU and memory limits of
// the containers, the largest of an init container's and the sum of the
// others', the root disk the sum of every container's ephemeral storage and
// each disk emptyDir's size limit (ADR 0193 item 4).
func TestCreateSizesTheVM(t *testing.T) {
	tests := []struct {
		name        string
		pods        PodReader
		mutate      func(*Pod)
		cpus        uint32
		memoryBytes uint64
		diskBytes   uint64
	}{
		{name: "the CPU and memory limits and the ephemeral-storage limit", pods: sizedPods("20Gi", "5Gi"), cpus: 1, memoryBytes: 1 << 30, diskBytes: 20 << 30},
		{name: "the ephemeral-storage request without a limit", pods: sizedPods("", "5Gi"), cpus: 1, memoryBytes: 1 << 30, diskBytes: 5 << 30},
		{name: "ephemeral storage of 10G is rounded down to 1 MiB", pods: sizedPods("10G", ""), cpus: 1, memoryBytes: 1 << 30, diskBytes: 10_000_000_000 / (1 << 20) * (1 << 20)},
		{name: "no ephemeral storage takes the default root disk", pods: sizedPods("", ""), cpus: 1, memoryBytes: 1 << 30, diskBytes: 8 << 30},
		{name: "no Pod reader takes the default figures", cpus: 3, memoryBytes: 768 << 20, diskBytes: 8 << 30},
		{
			name: "a container with no CPU or memory limit counts the default", pods: sizedPods("20Gi", ""), cpus: 3, memoryBytes: 768 << 20, diskBytes: 20 << 30,
			mutate: func(p *Pod) {
				p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("20Gi")}
			},
		},
		{
			name: "two containers sum, and the init container's largest limit is the floor", pods: sizedPods("2Gi", ""), cpus: 2, memoryBytes: 2 << 30, diskBytes: 2<<30 + 2<<30 + 8<<30,
			mutate: func(p *Pod) {
				side := p.Spec.Containers[0].DeepCopy()
				side.Name = "side"
				side.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse("2Gi")
				p.Spec.Containers = append(p.Spec.Containers, *side)
				p.Spec.InitContainers = []corev1.Container{{Name: "setup", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}}}}
			},
		},
		{
			name: "a disk emptyDir's size limit adds to the root disk", pods: sizedPods("2Gi", ""), cpus: 1, memoryBytes: 1 << 30, diskBytes: 2<<30 + 3<<30,
			mutate: func(p *Pod) {
				limit := resource.MustParse("3Gi")
				p.Spec.Volumes = []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err, rt := createSized(t, tt.pods, tt.mutate)
			require.NoError(t, err)
			req := rt.created["pod-1"]
			require.NotNil(t, req)
			assert.Equal(t, tt.cpus, req.GetResources().GetCpuCount())
			assert.Equal(t, tt.memoryBytes, req.GetResources().GetMemoryBytes())
			assert.Equal(t, tt.diskBytes, req.GetRootDiskBytes())
			require.NotNil(t, req.GetPod(), "the VM is the Pod form")
			assert.Empty(t, req.GetImageDigest())
		})
	}
}

// A Pod that cannot be read is unavailable, so the kubelet tries the create
// again, and nothing is made; the same Pod read is the control.
func TestCreateRefusesAnUnreadPod(t *testing.T) {
	failing := sizedPods("20Gi", "")
	failing.err = errors.New("the API server is not reached")
	err, rt := createSized(t, failing, nil)
	assert.Equal(t, codes.Unavailable, status.Code(err), "a failed read: %v", err)
	assert.Empty(t, rt.created)

	other := sizedPods("20Gi", "")
	pod := other.pods["team-a/ws-1"]
	pod.UID = "uid-2"
	other.pods["team-a/ws-1"] = pod
	err, rt = createSized(t, other, nil)
	assert.Equal(t, codes.Unavailable, status.Code(err), "another Pod of the name: %v", err)
	assert.Empty(t, rt.created)

	err, rt = createSized(t, sizedPods("20Gi", ""), nil)
	require.NoError(t, err, "the same Pod read")
	assert.Equal(t, uint64(20<<30), rt.created["pod-1"].GetRootDiskBytes())
}

func TestMachineDefaultsValidate(t *testing.T) {
	require.NoError(t, DefaultMachineDefaults.Validate())
	for _, d := range []MachineDefaults{
		{VCPUs: 0, MemoryBytes: 1 << 30, RootDiskBytes: 1 << 30},
		{VCPUs: 1, MemoryBytes: 0, RootDiskBytes: 1 << 30},
		{VCPUs: 1, MemoryBytes: 1<<30 + 1<<20, RootDiskBytes: 1 << 30},
		{VCPUs: 1, MemoryBytes: 1 << 30, RootDiskBytes: 0},
		{VCPUs: 1, MemoryBytes: 1 << 30, RootDiskBytes: 1<<30 + 512},
	} {
		assert.Error(t, d.Validate(), "%+v", d)
	}
}

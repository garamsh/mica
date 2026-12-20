package node

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// sizeDefaults are defaults no Pod of these tests states, so a figure taken
// from them is told apart from one read.
var sizeDefaults = MachineDefaults{VCPUs: 3, MemoryBytes: 768 << 20, RootDiskBytes: 8 << 30}

// sizedPods holds the test Pod whose container ws states the given
// ephemeral storage, beside a container other whose own is never the VM's.
func sizedPods(limit, request string) *fakePods {
	ws := corev1.Container{Name: "ws", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{}, Requests: corev1.ResourceList{}}}
	if limit != "" {
		ws.Resources.Limits[corev1.ResourceEphemeralStorage] = resource.MustParse(limit)
	}
	if request != "" {
		ws.Resources.Requests[corev1.ResourceEphemeralStorage] = resource.MustParse(request)
	}
	other := corev1.Container{Name: "other", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("99Gi")}}}
	return &fakePods{pods: map[string]Pod{"team-a/ws-1": {UID: "uid-1", Spec: corev1.PodSpec{Containers: []corev1.Container{other, ws}}}}}
}

// createSized creates the test Pod's container on a Shim sized by defaults
// and pods, and answers the create's error and the request mvmd took.
func createSized(t *testing.T, spec string, pods PodReader) (error, *fakeRuntime) {
	t.Helper()
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, shim.SetMachineSizing(sizeDefaults, pods))
	ctx := t.Context()
	_, err := shim.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = shim.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(spec)})
	return err, rt
}

func TestCreateSizesTheVM(t *testing.T) {
	noLimits := strings.Replace(testSpec, `"linux":`+kubeletResources+`,`, "", 1)
	require.NotEqual(t, testSpec, noLimits, "the linux object was taken out")
	tests := []struct {
		name        string
		spec        string
		pods        PodReader
		cpus        uint32
		memoryBytes uint64
		diskBytes   uint64
	}{
		{name: "the CPU and memory limits and the ephemeral-storage limit", spec: testSpec, pods: sizedPods("20Gi", "5Gi"), cpus: 1, memoryBytes: 1 << 30, diskBytes: 20 << 30},
		{name: "the ephemeral-storage request without a limit", spec: testSpec, pods: sizedPods("", "5Gi"), cpus: 1, memoryBytes: 1 << 30, diskBytes: 5 << 30},
		{name: "ephemeral storage of 10G is rounded down to 1 MiB", spec: testSpec, pods: sizedPods("10G", ""), cpus: 1, memoryBytes: 1 << 30, diskBytes: 10_000_000_000 / (1 << 20) * (1 << 20)},
		{name: "no ephemeral storage takes the default root disk", spec: testSpec, pods: sizedPods("", ""), cpus: 1, memoryBytes: 1 << 30, diskBytes: 8 << 30},
		{name: "no Pod reader takes the default root disk", spec: testSpec, cpus: 1, memoryBytes: 1 << 30, diskBytes: 8 << 30},
		{name: "no CPU or memory limit takes the default vCPUs and memory", spec: noLimits, pods: sizedPods("20Gi", ""), cpus: 3, memoryBytes: 768 << 20, diskBytes: 20 << 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err, rt := createSized(t, tt.spec, tt.pods)
			require.NoError(t, err)
			req := rt.created["ctr-1"]
			require.NotNil(t, req)
			assert.Equal(t, tt.cpus, req.GetResources().GetCpuCount())
			assert.Equal(t, tt.memoryBytes, req.GetResources().GetMemoryBytes())
			assert.Equal(t, tt.diskBytes, req.GetRootDiskBytes())
		})
	}
}

// A Pod that cannot be read is unavailable, so the kubelet tries the create
// again, and nothing is made; the same Pod read is the control.
func TestCreateRefusesAnUnreadPod(t *testing.T) {
	failing := sizedPods("20Gi", "")
	failing.err = errors.New("the API server is not reached")
	err, rt := createSized(t, testSpec, failing)
	assert.Equal(t, codes.Unavailable, status.Code(err), "a failed read: %v", err)
	assert.Empty(t, rt.created)

	other := sizedPods("20Gi", "")
	pod := other.pods["team-a/ws-1"]
	pod.UID = "uid-2"
	other.pods["team-a/ws-1"] = pod
	err, rt = createSized(t, testSpec, other)
	assert.Equal(t, codes.Unavailable, status.Code(err), "another Pod of the name: %v", err)
	assert.Empty(t, rt.created)

	err, rt = createSized(t, testSpec, sizedPods("20Gi", ""))
	require.NoError(t, err, "the same Pod read")
	assert.Equal(t, uint64(20<<30), rt.created["ctr-1"].GetRootDiskBytes())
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

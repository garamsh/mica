package node

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// podImage is the image every container of the test Pods runs.
const podImage = "registry.example/ws/base@" + testDigest

// fourContainerPod is a Pod of an init container, a sidecar and two regular
// containers, the second of which the default-container annotation names.
func fourContainerPod() *Pod {
	always := corev1.ContainerRestartPolicyAlways
	return &Pod{
		UID:         "uid-1",
		Annotations: map[string]string{annotationDefaultContainer: "worker"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "setup", Image: podImage},
				{Name: "proxy", Image: podImage, RestartPolicy: &always},
			},
			Containers: []corev1.Container{
				{Name: "ws", Image: podImage},
				{Name: "worker", Image: podImage},
			},
		},
	}
}

// containerSpec answers testSpec for the container of the Pod named name.
func containerSpec(name string) []byte {
	return []byte(strings.Replace(testSpec, `"io.kubernetes.cri.container-name":"ws"`, `"io.kubernetes.cri.container-name":"`+name+`"`, 1))
}

// podMachineFixture serves a Shim whose Pod ws-1 the API server holds as pod.
func podMachineFixture(t *testing.T, pod *Pod) (*fakeRuntime, *Shim, v1alpha1.ShimServiceClient) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, newFakeCluster(map[string]*Pod{"team-a/ws-1": pod})))
	return rt, shim, shimClient(t, path)
}

func createInPod(t *testing.T, api v1alpha1.ShimServiceClient, id, name string) {
	t.Helper()
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: id, SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: containerSpec(name)})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
}

// A Pod of an init container, a sidecar and two regular containers is one
// Machine: each container is made in it, and its exit and output reach its
// own process.
func TestAPodOfFourContainersIsOneMachine(t *testing.T) {
	rt, shim, api := podMachineFixture(t, fourContainerPod())
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)

	createInPod(t, api, "c-setup", "setup")
	rt.endContainer("sb-1", "c-setup", "set up\n", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	assert.Equal(t, uint32(0), waitFor(t, api, "c-setup", "").GetExit().GetStatus())
	for id, name := range map[string]string{"c-proxy": "proxy", "c-ws": "ws", "c-worker": "worker"} {
		createInPod(t, api, id, name)
	}
	rt.endContainer("sb-1", "c-worker", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3})
	rt.endContainer("sb-1", "c-ws", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, TermSignal: 15})

	assert.Equal(t, uint32(3), waitFor(t, api, "c-worker", "").GetExit().GetStatus(), "each container's exit is its own")
	assert.Equal(t, uint32(143), waitFor(t, api, "c-ws", "").GetExit().GetStatus())
	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "c-proxy"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "the sidecar runs on")
	assert.Len(t, rt.created, 1, "one Machine")
	for _, name := range []string{"c-setup", "c-proxy", "c-ws", "c-worker"} {
		require.NotNil(t, rt.ctrRequest("sb-1", name), name)
	}
	assert.Equal(t, "worker", record(t, shim, "sb-1").Layout.Main, "the default-container annotation names the main container")
}

// The Machine shares a PID namespace when the Pod does, and every container
// is made with the capabilities its spec names, even none.
func TestThePodMachineSharesItsPIDNamespaceAndKeepsCapabilities(t *testing.T) {
	pod := fourContainerPod()
	yes := true
	pod.Spec.ShareProcessNamespace = &yes
	rt, _, api := podMachineFixture(t, pod)
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	assert.True(t, rt.created["sb-1"].GetPod().GetShareProcessNamespace())
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	createInPod(t, api, "c-ws", "ws")
	req := rt.ctrRequest("sb-1", "c-ws")
	assert.True(t, req.GetCapabilitiesSet(), "the spec's capabilities are the container's, even when it names none")
	assert.Empty(t, req.GetCapabilities())

	rt2, _, api2 := podMachineFixture(t, fourContainerPod())
	_, err = api2.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	assert.False(t, rt2.created["sb-1"].GetPod().GetShareProcessNamespace(), "a Pod that does not share has no shared namespace")
}

// execContainer answers the container the runtime API's last exec ran in.
func execContainer(rt *fakeRuntime) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var last string
	for _, e := range rt.execs {
		last = e.req.GetContainer()
	}
	return last
}

// A node API call acts in the Pod's main container unless it names another by
// its Kubernetes name; a name the Pod has not is container-not-found, and a
// container that is not running is sandbox-not-running.
func TestNodeAPICallsActInTheNamedContainer(t *testing.T) {
	rt, shim, api := podMachineFixture(t, fourContainerPod())
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	createInPod(t, api, "c-worker", "worker")
	createInPod(t, api, "c-proxy", "proxy")

	authz := &tableAuthz{allowed: map[string][]nodeapi.Action{"alice": {nodeapi.ActionExec, nodeapi.ActionFileRead}}}
	srv := httptest.NewTLSServer(NewNodeAPI(shim, bearerAuthn{}, authz, cleanPods(), PortOptions{}, slog.New(slog.DiscardHandler)))
	t.Cleanup(srv.Close)
	exec := func(query string) *http.Response {
		return call(t, srv, "alice", sandboxPath+"/exec"+query, `{"command":["echo","hi"]}`)
	}

	require.Equal(t, http.StatusOK, exec("").StatusCode)
	assert.Equal(t, "c-worker", execContainer(rt), "the main container is the default")
	require.Equal(t, http.StatusOK, exec("?container=proxy").StatusCode)
	assert.Equal(t, "c-proxy", execContainer(rt), "a named container is the one the call acts in")

	resp := exec("?container=nope")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemContainerNotFound.TypeURI(), problemOf(t, resp).Type)
	resp = send(t, srv, http.MethodGet, "alice", sandboxPath+"/file?path=/etc/hostname&container=nope", "")
	assert.Equal(t, nodeapi.ProblemContainerNotFound.TypeURI(), problemOf(t, resp).Type, "a file call names a container too")

	// ws is declared but not created yet; the sidecar ended.
	resp = exec("?container=ws")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemSandboxNotRunning.TypeURI(), problemOf(t, resp).Type, "a container not running")
	rt.endContainer("sb-1", "c-proxy", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	waitFor(t, api, "c-proxy", "")
	resp = exec("?container=proxy")
	assert.Equal(t, nodeapi.ProblemSandboxNotRunning.TypeURI(), problemOf(t, resp).Type, "a container that ended")
}

// An image volume is named by its digest and made a VOLUME_MEDIUM_IMAGE
// volume of the Machine after its image is pulled; a tag is refused.
func TestAnImageVolumeIsPulledAndMountedByDigest(t *testing.T) {
	const volImage = "registry.example/data/set@" + testDigest
	pod := fourContainerPod()
	pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: volImage}}}}
	rt, _, api := podMachineFixture(t, pod)
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	var image *v1alpha2.Volume
	for _, v := range rt.created["sb-1"].GetPod().GetVolumes() {
		if v.GetName() == "data" {
			image = v
		}
	}
	require.NotNil(t, image)
	assert.Equal(t, v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, image.GetMedium())
	assert.Equal(t, testDigest, image.GetImageDigest())
	assert.Contains(t, rt.callsMade(), "PullImage registry.example/data/set@"+testDigest)

	tagged := fourContainerPod()
	tagged.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "registry.example/data/set:1"}}}}
	_, _, api = podMachineFixture(t, tagged)
	_, err = api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.Error(t, err, "a tag is not a digest")
	assert.Contains(t, err.Error(), "not pinned by a sha256 digest")
}

// A VM's restart ends its containers, which cannot start again, so each
// running one is created again under a new name and started, and a container
// that had ended is not run again (ADR 0193 item 1.6).
func TestAVMRestartRunsItsRunningContainersAgain(t *testing.T) {
	rt, shim, api := podMachineFixture(t, fourContainerPod())
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	createInPod(t, api, "c-setup", "setup")
	rt.endContainer("sb-1", "c-setup", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	waitFor(t, api, "c-setup", "")
	createInPod(t, api, "c-worker", "worker")

	h := shim.heldVMs()[nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}]
	require.NoError(t, shim.restartVM(ctx, h, &v1alpha2.Hardware{}))

	calls := rt.callsMade()
	assert.Contains(t, calls, "CreateContainer sb-1 c-worker-r1", "the running container is made again under a new name")
	assert.Contains(t, calls, "StartContainer sb-1 c-worker-r1")
	assert.NotContains(t, calls, "CreateContainer sb-1 c-setup-r1", "an ended container is not run again")
	assert.Equal(t, "c-worker-r1", record(t, shim, "c-worker").Name, "the record keeps its id and holds the new name")
}

// A Pod whose containers read a Pod field other than its namespace has no
// template: its Pods differ in what the template would have baked in.
func TestAFieldRefOtherThanTheNamespaceHasNoTemplate(t *testing.T) {
	envOf := func(path string) corev1.PodSpec {
		return corev1.PodSpec{InitContainers: []corev1.Container{{Name: "setup", Env: []corev1.EnvVar{{Name: "X", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}}}}}}
	}
	assert.False(t, hasFieldRef(envOf("metadata.namespace")))
	assert.True(t, hasFieldRef(envOf("metadata.name")))
	assert.True(t, hasFieldRef(envOf("status.podIP")))
}

package node

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

// A container with runAsNonRoot, its own or its Pod's, whose process the spec
// runs as uid 0 is refused before anything is made, as the kubelet refuses
// it; one whose spec runs it as another uid is made with that user, and a
// container that sets runAsNonRoot false overrides its Pod's.
func TestAContainerWithRunAsNonRootIsRefusedAsRoot(t *testing.T) {
	yes, no := true, false
	pod := fourContainerPod()
	pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: &yes}
	pod.Spec.Containers[1].SecurityContext = &corev1.SecurityContext{RunAsNonRoot: &no}
	rt, _, api := podMachineFixture(t, pod)
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	asRoot := func(name string) []byte {
		return []byte(strings.Replace(string(containerSpec(name)), `"user":{"uid":1000,"gid":1000}`, `"user":{"uid":0,"gid":0}`, 1))
	}
	require.Contains(t, string(asRoot("ws")), `"user":{"uid":0,"gid":0}`, "the spec runs the process as root")

	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "c-ws", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: asRoot("ws")})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.ErrorContains(t, err, "runAsNonRoot")
	assert.Nil(t, rt.ctrRequest("sb-1", "c-ws"), "nothing is made for the refused container")

	// Control: the same container as uid 1000 is made, with that user.
	createInPod(t, api, "c-ws", "ws")
	require.NotNil(t, rt.ctrRequest("sb-1", "c-ws"))
	assert.Equal(t, "1000:1000", rt.ctrRequest("sb-1", "c-ws").GetUser())

	// A container's runAsNonRoot false overrides its Pod's true.
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "c-worker", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: asRoot("worker")})
	require.NoError(t, err)
	assert.Equal(t, "0:0", rt.ctrRequest("sb-1", "c-worker").GetUser())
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
	assert.Eventually(t, func() bool { return execContainer(rt) == "c-worker" }, 2*time.Second, 5*time.Millisecond, "the main container is the default")
	require.Equal(t, http.StatusOK, exec("?container=proxy").StatusCode)
	assert.Eventually(t, func() bool { return execContainer(rt) == "c-proxy" }, 2*time.Second, 5*time.Millisecond, "a named container is the one the call acts in")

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

// A VM's restart ends its containers, and each running one is started again
// under its name on its kept layer, and a container that had ended is not run
// again (ADR 0193 item 1.6).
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
	count := func(call string) int { return strings.Count("\n"+strings.Join(calls, "\n")+"\n", "\n"+call+"\n") }
	assert.Equal(t, 1, count("CreateContainer sb-1 c-worker"), "the running container is not made again")
	assert.Equal(t, 2, count("StartContainer sb-1 c-worker"), "it is started again under its name")
	assert.Equal(t, 1, count("StartContainer sb-1 c-setup"), "an ended container is not run again")
	assert.Equal(t, "c-worker", record(t, shim, "c-worker").Name)
}

// A runtime of a release before the one that starts a container on its kept layer
// would end the Pod's containers at a VM's restart for good, so it makes no Pod's VM.
func TestAPodNeedsTheReleaseThatRestartsAContainerOnItsKeptLayer(t *testing.T) {
	rt, _, api := podMachineFixture(t, fourContainerPod())
	rt.release = podFormRelease - 1
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "needs release 14")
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

// A node agent that restarts adopts the Pod's running Machine and its
// containers as they are: it makes none again, a container that had ended,
// an init container among them, stays ended, and one that ended meanwhile is
// answered with the exit its Machine recorded.
func TestARestartedNodeAgentAdoptsTheMachineAndItsContainers(t *testing.T) {
	rt := newFakeRuntime()
	client := rt.serve(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	cluster := newFakeCluster(map[string]*Pod{"team-a/ws-1": fourContainerPod()})
	first, firstShim := serveShim(t, statePath, rt, client)
	require.NoError(t, firstShim.SetMachineSizing(DefaultMachineDefaults, cluster))
	api := shimClient(t, first)
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	createInPod(t, api, "c-setup", "setup")
	rt.endContainer("sb-1", "c-setup", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	waitFor(t, api, "c-setup", "")
	for id, name := range map[string]string{"c-proxy": "proxy", "c-worker": "worker"} {
		createInPod(t, api, id, name)
	}
	firstShim.Close()
	rt.endContainer("sb-1", "c-worker", "", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 5})
	made := len(rt.callsMade())

	second, secondShim := serveShim(t, statePath, rt, client)
	require.NoError(t, secondShim.SetMachineSizing(DefaultMachineDefaults, cluster))
	api = shimClient(t, second)
	assert.Equal(t, uint32(5), waitFor(t, api, "c-worker", "").GetExit().GetStatus(), "the exit the Machine recorded while the node agent was away")
	assert.Equal(t, uint32(0), waitFor(t, api, "c-setup", "").GetExit().GetStatus(), "an init container that ended stays ended")
	state, err := api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "c-proxy"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "the sidecar runs on")
	for _, call := range rt.callsMade()[made:] {
		assert.NotRegexp(t, `^(CreateContainer|StartContainer|StopContainer|DeleteContainer|StopMachine|StartMachine|CreateMachine|RestoreMachine) `, call, "nothing is made again")
	}
}

func limited(name, cpu, memory string) corev1.Container {
	return corev1.Container{Name: name, Image: "r/" + name + "@sha256:a", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}}}
}

// The Pod limit counts a sidecar init container in the sum with the regular
// containers, and an init container that is not a sidecar only at its own
// peak, beside the sidecars started before it (ADR 0193 item 4.1).
func TestThePodLimitCountsSidecarsInTheSum(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	sidecar := limited("side", "1", "1Gi")
	sidecar.RestartPolicy = &always
	defaults := DefaultMachineDefaults
	for name, tc := range map[string]struct {
		spec          corev1.PodSpec
		cpu, memoryGi uint64
	}{
		"regular containers alone":                        {corev1.PodSpec{Containers: []corev1.Container{limited("a", "2", "2Gi"), limited("b", "1", "1Gi")}}, 3000, 3},
		"a sidecar is in the sum":                         {corev1.PodSpec{InitContainers: []corev1.Container{sidecar}, Containers: []corev1.Container{limited("a", "2", "2Gi"), limited("b", "1", "1Gi")}}, 4000, 4},
		"an init container is a peak, not in the sum":     {corev1.PodSpec{InitContainers: []corev1.Container{limited("init", "1", "1Gi")}, Containers: []corev1.Container{limited("a", "2", "2Gi")}}, 2000, 2},
		"an init container beside the sidecars before it": {corev1.PodSpec{InitContainers: []corev1.Container{sidecar, limited("init", "4", "6Gi")}, Containers: []corev1.Container{limited("a", "1", "1Gi")}}, 5000, 7},
	} {
		got := podLimit(tc.spec, defaults)
		assert.Equal(t, tc.cpu, got.cpu, name)
		assert.Equal(t, tc.memoryGi<<30, got.memory, name)
	}
}

// The template's VM runs the Pod's init containers first, then its sidecars,
// then its regular containers, whatever order the creates came in.
func TestATemplateRunsTheInitContainersFirst(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	spec := corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init-a", Image: "r/a@sha256:a"}, {Name: "side", Image: "r/s@sha256:a", RestartPolicy: &always}, {Name: "init-b", Image: "r/b@sha256:a"}},
		Containers:     []corev1.Container{{Name: "main", Image: "r/m@sha256:a"}, {Name: "other", Image: "r/o@sha256:a"}},
	}
	var creates []templateCreate
	for _, n := range []string{"other", "init-b", "main", "side", "init-a"} {
		creates = append(creates, templateCreate{req: &v1alpha2.CreateContainerRequest{KubernetesName: n}})
	}
	var got []string
	for _, c := range orderCreates(newLayout(spec, nil, nil), creates) {
		got = append(got, c.req.GetKubernetesName())
	}
	assert.Equal(t, []string{"init-a", "side", "init-b", "main", "other"}, got, "the Pod's own order: init containers and sidecars as listed, then the regular ones")
}

// A restored VM's container is matched to a create by its Kubernetes name and
// its image digest, and each only once; another image or a name taken is no
// match.
func TestARestoredContainerIsMatchedByNameAndImage(t *testing.T) {
	s := &Shim{recs: &records{Containers: map[string]*container{}}}
	mk := func(id, kname, digest, name string) *container {
		c := &container{ID: id, SandboxID: "sb", Kind: kindContainer, Proc: &process{}, KubernetesName: kname, ImageDigest: digest, Name: name}
		s.recs.Containers[id] = c
		return c
	}
	m := &v1alpha2.Machine{Containers: []*v1alpha2.Container{
		{Name: "held-1", KubernetesName: "ws", ImageDigest: "sha256:a"},
		{Name: "held-2", KubernetesName: "ws", ImageDigest: "sha256:a"},
		{Name: "held-3", KubernetesName: "proxy", ImageDigest: "sha256:b"},
	}}
	first := mk("c-1", "ws", "sha256:a", "")
	assert.Equal(t, "held-1", s.untaken(first, m), "the control: the same name and image")
	first.Name = "held-1"
	second := mk("c-2", "ws", "sha256:a", "")
	assert.Equal(t, "held-2", s.untaken(second, m), "one the first holds is not given twice")
	assert.Equal(t, "", s.untaken(mk("c-3", "ws", "sha256:z", ""), m), "another image of the same name is no match")
	assert.Equal(t, "", s.untaken(mk("c-4", "nope", "sha256:a", ""), m), "another name with the same image is no match")
	assert.Equal(t, "held-3", s.untaken(mk("c-5", "proxy", "sha256:b", ""), m))
}

// The containers of a sandbox that is stopped end 137, and one whose VM
// ended under it 255 (ADR 0193 item 6).
func TestTheContainersOfAStoppedSandboxEnd137(t *testing.T) {
	rt, shim, api := podMachineFixture(t, fourContainerPod())
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
	require.NoError(t, err)
	createInPod(t, api, "c-worker", "worker")
	createInPod(t, api, "c-proxy", "proxy")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: "sb-1", Signal: 15})
	require.NoError(t, err)
	waitFor(t, api, "sb-1", "")
	for _, id := range []string{"c-worker", "c-proxy"} {
		assert.Equal(t, uint32(137), waitFor(t, api, id, "").GetExit().GetStatus(), id+" ended with its sandbox's stop")
	}
	_ = rt
	_ = shim
}

// createSandbox creates the sandbox of the Pod ws-1, which plans its VM.
func createSandbox(t *testing.T, api v1alpha1.ShimServiceClient) error {
	t.Helper()
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	return err
}

// A Pod that mounts a volume of a kind the VM does not carry does not start,
// and the refusal names the volume, the kind and what to do.
func TestAMountedVolumeTheVMDoesNotCarryIsRefused(t *testing.T) {
	for kind, source := range map[string]corev1.VolumeSource{
		"configMap":             {ConfigMap: &corev1.ConfigMapVolumeSource{}},
		"secret":                {Secret: &corev1.SecretVolumeSource{}},
		"projected":             {Projected: &corev1.ProjectedVolumeSource{}},
		"downwardAPI":           {DownwardAPI: &corev1.DownwardAPIVolumeSource{}},
		"persistentVolumeClaim": {PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}},
		"ephemeral":             {Ephemeral: &corev1.EphemeralVolumeSource{}},
		"hostPath":              {HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
		"csi":                   {CSI: &corev1.CSIVolumeSource{Driver: "d"}},
		"nfs":                   {NFS: &corev1.NFSVolumeSource{Server: "s", Path: "/"}},
	} {
		t.Run(kind, func(t *testing.T) {
			pod := fourContainerPod()
			pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: source}}
			pod.Spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
			rt, _, api := podMachineFixture(t, pod)
			err := createSandbox(t, api)
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Contains(t, err.Error(), `the volume "data" is of kind `+kind+`,`)
			assert.Contains(t, err.Error(), "use an emptyDir or an image volume, or remove its mount")
			assert.NotContains(t, rt.created, "sb-1")
		})
	}
}

// A claim used as a block device is mounted too.
func TestABlockDeviceOfAClaimIsRefused(t *testing.T) {
	pod := fourContainerPod()
	pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
	pod.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "data", DevicePath: "/dev/data"}}
	_, _, api := podMachineFixture(t, pod)
	require.ErrorContains(t, createSandbox(t, api), "persistentVolumeClaim")
}

// The service account token volume Kubernetes adds by itself is left out of
// the VM and refuses nothing; the same volume mounted elsewhere is refused.
func TestTheServiceAccountTokenVolumeIsLeftOut(t *testing.T) {
	const name = "kube-api-access-x7k2q"
	tokenPod := func(mountPath string) *Pod {
		pod := fourContainerPod()
		pod.Spec.Volumes = []corev1.Volume{{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{}}}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: name, MountPath: mountPath, ReadOnly: true}}
		return pod
	}
	rt, _, api := podMachineFixture(t, tokenPod("/var/run/secrets/kubernetes.io/serviceaccount"))
	require.NoError(t, createSandbox(t, api))
	require.Contains(t, rt.created, "sb-1")
	assert.Empty(t, rt.created["sb-1"].GetPod().GetVolumes())

	_, _, api = podMachineFixture(t, tokenPod("/token"))
	require.ErrorContains(t, createSandbox(t, api), "of kind projected,")
}

// A volume no container mounts refuses nothing.
func TestAnUnmountedVolumeRefusesNothing(t *testing.T) {
	pod := fourContainerPod()
	pod.Spec.Volumes = []corev1.Volume{{Name: "unused", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}}}
	rt, _, api := podMachineFixture(t, pod)
	require.NoError(t, createSandbox(t, api))
	require.Contains(t, rt.created, "sb-1")
	assert.Empty(t, rt.created["sb-1"].GetPod().GetVolumes())
}

package node

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

const testProbes = `[{"name":"http","httpGet":{"port":8080,"path":"/healthz"},"initialDelay":"2s","period":"5s","failureThreshold":2},` +
	`{"name":"agent","exec":{"argv":["/bin/agent","--check"]}},{"name":"ssh","tcp":{"port":22}}]`

// wantTestProbes is what testProbes holds.
func wantTestProbes() []*v1alpha2.Probe {
	return []*v1alpha2.Probe{
		{Name: "http", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 8080, Path: "/healthz"}},
			InitialDelay: durationpb.New(2 * time.Second), Period: durationpb.New(5 * time.Second), FailureThreshold: 2},
		{Name: "agent", Kind: &v1alpha2.Probe_Exec{Exec: &v1alpha2.ExecProbe{Argv: []string{"/bin/agent", "--check"}}}},
		{Name: "ssh", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 22}}},
	}
}

func assertProbes(t *testing.T, want, got []*v1alpha2.Probe) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		assert.True(t, proto.Equal(want[i], got[i]), "probe %d is %v, not %v", i, got[i], want[i])
	}
}

// specWithProbes answers testSpec with AnnotationProbes set to value, as
// containerd copies the Pod's annotation into the container's spec.
func specWithProbes(t *testing.T, value string) []byte {
	t.Helper()
	var spec map[string]any
	require.NoError(t, json.Unmarshal([]byte(testSpec), &spec))
	spec["annotations"].(map[string]any)[AnnotationProbes] = value
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	return raw
}

func TestSpecProbes(t *testing.T) {
	plain, err := parseSpec([]byte(testSpec))
	require.NoError(t, err)
	got, err := plain.probes()
	require.NoError(t, err)
	assert.Nil(t, got, "a spec without the annotation gives the VM no probes")

	for name, c := range map[string]struct {
		value  string
		want   []*v1alpha2.Probe
		refuse string
	}{
		"each kind":                      {value: testProbes, want: wantTestProbes()},
		"the proto field names":          {value: `[{"name":"h","http_get":{"port":80,"path":"/"},"initial_delay":"1s"}]`, want: []*v1alpha2.Probe{{Name: "h", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 80, Path: "/"}}, InitialDelay: durationpb.New(time.Second)}}},
		"an empty array":                 {value: `[]`, want: []*v1alpha2.Probe{}},
		"not JSON":                       {value: `http:8080`, refuse: "not a JSON array"},
		"an object, not an array":        {value: `{"name":"http","tcp":{"port":80}}`, refuse: "not a JSON array"},
		"a field no probe has":           {value: `[{"name":"http","tcp":{"port":80},"readiness":true}]`, refuse: "item 0 is not a probe"},
		"a duration that is no duration": {value: `[{"name":"t","tcp":{"port":80},"period":"often"}]`, refuse: "item 0 is not a probe"},
		"two kinds":                      {value: `[{"name":"t","tcp":{"port":80},"exec":{"argv":["true"]}}]`, refuse: "item 0 is not a probe"},
		"a probe the agent refuses":      {value: `[{"name":"t","tcp":{"port":80}},{"name":"h","httpGet":{"port":0,"path":"/"}}]`, refuse: `probe "h": port 0`},
		"one name twice":                 {value: `[{"name":"t","tcp":{"port":80}},{"name":"t","tcp":{"port":81}}]`, refuse: `probe "t": the name is given twice`},
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := parseSpec(specWithProbes(t, c.value))
			require.NoError(t, err)
			require.Equal(t, c.value, spec.Annotations[AnnotationProbes], "the spec carries the annotation")
			got, err := spec.probes()
			if c.refuse != "" {
				assert.ErrorContains(t, err, c.refuse)
				assert.ErrorContains(t, err, AnnotationProbes, "the refusal names the annotation")
				return
			}
			require.NoError(t, err)
			assertProbes(t, c.want, got)
		})
	}
}

// createPodWithSpec creates and starts the sandbox pod-1 and its container
// ctr-1 from spec, answering the container create's error.
func createPodWithSpec(t *testing.T, api v1alpha1.ShimServiceClient, spec []byte) error {
	t.Helper()
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
	if err != nil {
		return err
	}
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	if _, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec}); err != nil {
		return err
	}
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	return nil
}

// The Pod's probes are its VM's, and a probe the agent would refuse refuses
// the container's create before anything is pulled or held.
func TestCreateGivesTheVMThePodsProbes(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, createPodWithSpec(t, shimClient(t, path), specWithProbes(t, testProbes)))
	req := rt.ctrRequest("pod-1", "ctr-1")
	require.NotNil(t, req)
	assertProbes(t, wantTestProbes(), req.GetProbes())

	rt = newFakeRuntime()
	path, _ = serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	err := createPodWithSpec(t, api, specWithProbes(t, `[{"name":"http","httpGet":{"port":8080,"path":"healthz"}}]`))
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a probe path the agent refuses: %v", err)
	assert.ErrorContains(t, err, `probe "http"`)
	_, err = api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	assert.Equal(t, codes.NotFound, status.Code(err), "a refused create holds nothing")
	assert.Empty(t, rt.pulled, "a refused create pulls nothing")
	assert.Empty(t, rt.ctrs["pod-1"], "a refused create makes no container")
}

// GuestReady follows the probes the Pod gave its VM: pending until the guest
// sends a result for each, False naming the probe that fails, True once all
// pass.
func TestGuestReadyFollowsThePodsProbes(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	require.NoError(t, createPodWithSpec(t, shimClient(t, path), specWithProbes(t, testProbes)))
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {ResourceVersion: "1", Annotations: map[string]string{}}}}
	r := NewReporter(shim, sandboxes, "https://10.0.0.5:7443", time.Hour, testLog())
	agent := &v1alpha2.GuestAgent{Version: "1.4.0"}
	result := func(name string, s v1alpha2.ProbeStatus, failure string) *v1alpha2.ProbeResult {
		return &v1alpha2.ProbeResult{Name: name, Status: s, LastFailure: failure}
	}
	const (
		passing = v1alpha2.ProbeStatus_PROBE_STATUS_PASSING
		failing = v1alpha2.ProbeStatus_PROBE_STATUS_FAILING
	)

	rt.setGuest("pod-1", agent)
	r.report(t.Context())
	c := guestCondition(t, sandboxes)
	assert.Equal(t, metav1.ConditionUnknown, c.Status)
	assert.Equal(t, ReasonProbePending, c.Reason)
	assert.Equal(t, "no result yet: http, agent, ssh", c.Message)

	rt.setGuest("pod-1", agent, result("http", failing, "status 503"), result("agent", passing, ""), result("ssh", passing, ""))
	r.now = func() time.Time { return time.Now().Add(time.Minute) }
	r.report(t.Context())
	c = guestCondition(t, sandboxes)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonProbeFailing, c.Reason)
	assert.Equal(t, "failing: http (status 503)", c.Message)

	rt.setGuest("pod-1", agent, result("http", passing, ""), result("agent", passing, ""), result("ssh", passing, ""))
	r.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	r.report(t.Context())
	c = guestCondition(t, sandboxes)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, ReasonGuestReady, c.Reason)
	assert.Contains(t, c.Message, "3 probes pass")
}

package node

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// newWindowShim serves a node agent of release v0.3.0.
func newWindowShim(t *testing.T) (*fakeRuntime, *Shim, v1alpha1.ShimServiceClient, *Window) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, t.TempDir()+"/state.json", rt, rt.serve(t))
	w := NewWindow("v0.3.0")
	shim.SetWindow(w)
	return rt, shim, shimClient(t, path), w
}

// A shim a minor apart either way is served; one further is refused, and the
// Node's condition says so.
func TestInfoRefusesAShimOutsideTheReleaseWindow(t *testing.T) {
	_, _, client, w := newWindowShim(t)
	for _, r := range []string{"v0.3.0", "v0.2.4", "v0.4.0", ""} {
		info, err := client.Info(t.Context(), &v1alpha1.InfoRequest{Release: r})
		require.NoError(t, err, r)
		assert.Equal(t, "v0.3.0", info.GetRelease())
	}
	_, err := client.Info(t.Context(), &v1alpha1.InfoRequest{Release: "v0.1.0"})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "the shim of v0.1.0 and the node agent of v0.3.0")
	st, reason, _ := w.Condition()
	assert.Equal(t, corev1.ConditionFalse, st)
	assert.Equal(t, ReasonShimOutside, reason)
}

// While the controller is of a release the node agent is outside the window
// of, a new container is refused and the VM already running runs on; once it
// is within, the container is created.
func TestCreateIsRefusedWhileTheControllerIsOutsideTheReleaseWindow(t *testing.T) {
	rt, _, client, w := newWindowShim(t)
	w.Controller("v0.3.1")
	startPod(t, client, "pod-1", "ctr-1")

	w.Controller("v0.5.0")
	ctx := t.Context()
	_, err := client.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "outside the release window of mvm-controller of v0.5.0")
	st, err := client.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus(), "the VM held runs on")
	assert.Empty(t, callsWith(rt, "StopMachine"))

	w.Controller("v0.4.0")
	startPod(t, client, "pod-2", "ctr-2")
}

// fakeReleases answers each RuntimeClass's release, and fails the read of
// one whose release is errRead.
type fakeReleases map[string]string

const errRead = "(read fails)"

func (f fakeReleases) ControllerRelease(_ context.Context, rc string) (string, error) {
	if f[rc] == errRead {
		return "", errors.New("the API server is not answering")
	}
	return f[rc], nil
}

type fakeNodeConditions struct{ written []corev1.NodeCondition }

func (f *fakeNodeConditions) SetNodeCondition(_ context.Context, _ string, c corev1.NodeCondition) error {
	f.written = append(f.written, c)
	return nil
}

// The reporter reads the controller's release from the handlers'
// RuntimeClasses and writes the window on the Node when it changes.
func TestWindowReporterWritesTheReleaseWindowOnTheNode(t *testing.T) {
	w := NewWindow("v0.3.0")
	releases := fakeReleases{"mvmd-computer": "v0.3.2"}
	nodes := &fakeNodeConditions{}
	r := NewWindowReporter(w, releases, nodes, "node-1", []string{"mvmd-computer", "mvmd-light"}, 0, testLog())
	require.NoError(t, w.Shim("v0.3.0"))

	r.pass(t.Context())
	require.Len(t, nodes.written, 1)
	assert.Equal(t, WindowConditionType, nodes.written[0].Type)
	assert.Equal(t, corev1.ConditionTrue, nodes.written[0].Status)
	assert.Equal(t, "node agent v0.3.0, shim v0.3.0, controller v0.3.2", nodes.written[0].Message)
	r.pass(t.Context())
	assert.Len(t, nodes.written, 1, "an unchanged window is not written again")

	releases["mvmd-computer"] = "v0.5.0"
	r.pass(t.Context())
	require.Len(t, nodes.written, 2)
	assert.Equal(t, corev1.ConditionFalse, nodes.written[1].Status)
	assert.Equal(t, ReasonControllerOutside, nodes.written[1].Reason)
	assert.Error(t, w.Refusal())

	releases["mvmd-computer"], releases["mvmd-light"] = errRead, errRead
	r.pass(t.Context())
	assert.Len(t, nodes.written, 2, "a failed read leaves the condition as it was")
	assert.Error(t, w.Refusal(), "a failed read keeps the refusal of the last release known")

	releases["mvmd-light"] = ""
	delete(releases, "mvmd-computer")
	r.pass(t.Context())
	require.Len(t, nodes.written, 3)
	assert.Equal(t, corev1.ConditionUnknown, nodes.written[2].Status, "a controller that wrote no release is not checked")
	assert.NoError(t, w.Refusal())
}

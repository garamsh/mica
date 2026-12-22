package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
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
	assert.Contains(t, err.Error(), "outside the release window of mica-controller of v0.5.0")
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

type fakeNodeConditions struct{ all []corev1.NodeCondition }

func (f *fakeNodeConditions) SetNodeCondition(_ context.Context, _ string, c corev1.NodeCondition) error {
	f.all = append(f.all, c)
	return nil
}

// of answers the conditions of type t written, in order.
func (f *fakeNodeConditions) of(t corev1.NodeConditionType) []corev1.NodeCondition {
	var out []corev1.NodeCondition
	for _, c := range f.all {
		if c.Type == t {
			out = append(out, c)
		}
	}
	return out
}

type fakeWarnings struct{ reasons, messages []string }

func (f *fakeWarnings) RecordNodeWarning(_ context.Context, _, reason, message string) error {
	f.reasons, f.messages = append(f.reasons, reason), append(f.messages, message)
	return nil
}

// The reporter reads the controller's release from the handlers'
// RuntimeClasses and writes the window on the Node when it changes.
func TestWindowReporterWritesTheReleaseWindowOnTheNode(t *testing.T) {
	w := NewWindow("v0.3.0")
	releases := fakeReleases{"mica-computer": "v0.3.2"}
	nodes := &fakeNodeConditions{}
	r := NewWindowReporter(w, releases, nodes, nil, "node-1", []string{"mica-computer", "mica-light"}, 0, testLog())
	require.NoError(t, w.Shim("v0.3.0"))

	r.pass(t.Context())
	require.Len(t, nodes.of(WindowConditionType), 1)
	assert.Equal(t, WindowConditionType, nodes.of(WindowConditionType)[0].Type)
	assert.Equal(t, corev1.ConditionTrue, nodes.of(WindowConditionType)[0].Status)
	assert.Equal(t, "node agent v0.3.0, shim v0.3.0, controller v0.3.2", nodes.of(WindowConditionType)[0].Message)
	r.pass(t.Context())
	assert.Len(t, nodes.of(WindowConditionType), 1, "an unchanged window is not written again")

	releases["mica-computer"] = "v0.5.0"
	r.pass(t.Context())
	require.Len(t, nodes.of(WindowConditionType), 2)
	assert.Equal(t, corev1.ConditionFalse, nodes.of(WindowConditionType)[1].Status)
	assert.Equal(t, ReasonControllerOutside, nodes.of(WindowConditionType)[1].Reason)
	assert.Error(t, w.Refusal())

	releases["mica-computer"], releases["mica-light"] = errRead, errRead
	r.pass(t.Context())
	assert.Len(t, nodes.of(WindowConditionType), 2, "a failed read leaves the condition as it was")
	assert.Error(t, w.Refusal(), "a failed read keeps the refusal of the last release known")

	releases["mica-light"] = ""
	delete(releases, "mica-computer")
	r.pass(t.Context())
	require.Len(t, nodes.of(WindowConditionType), 3)
	assert.Equal(t, corev1.ConditionUnknown, nodes.of(WindowConditionType)[2].Status, "a controller that wrote no release is not checked")
	assert.NoError(t, w.Refusal())
}

// The shim's release is checked against the first that outlasts a restart of
// the node agent: an earlier one is False, an unknown one Unknown.
func TestShimCurrentIsFalseForAShimThatEndsVMsAtARestart(t *testing.T) {
	for _, tc := range []struct {
		shim   string
		status corev1.ConditionStatus
		reason string
	}{
		{"", corev1.ConditionUnknown, ReasonReleaseWindowUnstated},
		{"not-a-release", corev1.ConditionUnknown, ReasonReleaseWindowUnstated},
		{"v0.1.0-dev.9", corev1.ConditionFalse, ReasonShimBehind},
		{"v0.1.0-dev.14", corev1.ConditionFalse, ReasonShimBehind},
		{"v0.1.0-dev.15", corev1.ConditionTrue, ReasonShimCurrent},
		{"v0.1.0-dev.17", corev1.ConditionTrue, ReasonShimCurrent},
		{"v0.1.0", corev1.ConditionTrue, ReasonShimCurrent},
	} {
		w := NewWindow("v0.1.0-dev.17")
		_ = w.Shim(tc.shim)
		status, reason, message := w.ShimCurrent()
		assert.Equal(t, tc.status, status, tc.shim)
		assert.Equal(t, tc.reason, reason, tc.shim)
		if tc.status == corev1.ConditionFalse {
			assert.Contains(t, message, "the shim is of "+tc.shim+", before "+RestartSafeShim, tc.shim)
		}
	}
}

// The reporter writes whether the shim outlasts a restart on the Node, and
// records one Warning Event when it turns False, not one at every pass.
func TestWindowReporterWarnsOnTheNodeOfAShimThatEndsVMsAtARestart(t *testing.T) {
	w := NewWindow("v0.1.0-dev.17")
	nodes, warnings := &fakeNodeConditions{}, &fakeWarnings{}
	r := NewWindowReporter(w, fakeReleases{"mica-light": "v0.1.0-dev.17"}, nodes, warnings, "node-1", []string{"mica-light"}, 0, testLog())

	r.pass(t.Context())
	require.Len(t, nodes.of(ShimCurrentConditionType), 1)
	assert.Equal(t, corev1.ConditionUnknown, nodes.of(ShimCurrentConditionType)[0].Status, "no shim has stated its release yet")
	assert.Empty(t, warnings.reasons)

	require.NoError(t, w.Shim("v0.1.0-dev.9"))
	select {
	case <-w.seen:
	default:
		t.Fatal("a shim's Info does not wake the reporter")
	}
	r.pass(t.Context())
	r.pass(t.Context())
	written := nodes.of(ShimCurrentConditionType)
	require.Len(t, written, 2, "an unchanged condition is not written again")
	assert.Equal(t, corev1.ConditionFalse, written[1].Status)
	assert.Equal(t, ReasonShimBehind, written[1].Reason)
	assert.Equal(t, []string{ReasonShimBehind}, warnings.reasons, "one Warning Event, when it turned False")
	assert.Contains(t, warnings.messages[0], "v0.1.0-dev.9")

	require.NoError(t, w.Shim("v0.1.0-dev.17"))
	r.pass(t.Context())
	written = nodes.of(ShimCurrentConditionType)
	require.Len(t, written, 3)
	assert.Equal(t, corev1.ConditionTrue, written[2].Status)
	assert.Len(t, warnings.reasons, 1)
}

// A restarted node agent still knows the shim of the Pods it holds, which do
// not call Info again: the release the last shim stated is in its records.
func TestARestartedNodeAgentKeepsTheShimsRelease(t *testing.T) {
	rt := newFakeRuntime()
	state := t.TempDir() + "/state.json"
	path, _ := serveShim(t, state, rt, rt.serve(t))
	_, err := shimClient(t, path).Info(t.Context(), &v1alpha1.InfoRequest{Release: "v0.1.0-dev.9"})
	require.NoError(t, err)

	restarted, err := NewShim(state, Runtimes{testHandler: rt.serve(t)}, testLog(), time.Hour)
	require.NoError(t, err)
	t.Cleanup(restarted.Close)
	w := NewWindow("v0.1.0-dev.17")
	restarted.SetWindow(w)
	assert.Equal(t, "v0.1.0-dev.9", w.ShimRelease())
	status, _, _ := w.ShimCurrent()
	assert.Equal(t, corev1.ConditionFalse, status)
}

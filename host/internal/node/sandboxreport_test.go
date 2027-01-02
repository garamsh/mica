package node

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// fakeSandboxes holds Sandboxes in memory, each write bumping its version
// and one against an older version refused as a conflict.
type fakeSandboxes struct {
	mu      sync.Mutex
	objects map[nodeapi.Sandbox]*SandboxObject
	reads   map[nodeapi.Sandbox]int
	writes  int
}

func (f *fakeSandboxes) readsOf(ref nodeapi.Sandbox) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[ref]
}

func (f *fakeSandboxes) Sandbox(_ context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reads == nil {
		f.reads = map[nodeapi.Sandbox]int{}
	}
	f.reads[ref]++
	o, ok := f.objects[ref]
	if !ok {
		return SandboxObject{}, ErrSandboxNotFound
	}
	out := *o
	out.Annotations = map[string]string{}
	maps.Copy(out.Annotations, o.Annotations)
	out.Conditions = append([]metav1.Condition(nil), o.Conditions...)
	return out, nil
}

// bump takes a write of ref. The caller holds f.mu.
func (f *fakeSandboxes) bump(ref nodeapi.Sandbox, rv string) (*SandboxObject, error) {
	o, ok := f.objects[ref]
	if !ok {
		return nil, ErrSandboxNotFound
	}
	if o.ResourceVersion != rv {
		return nil, ErrSandboxConflict
	}
	n, _ := strconv.Atoi(o.ResourceVersion)
	o.ResourceVersion = strconv.Itoa(n + 1)
	f.writes++
	return o, nil
}

func (f *fakeSandboxes) SetAnnotation(_ context.Context, ref nodeapi.Sandbox, rv, key string, value *string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, err := f.bump(ref, rv)
	if err != nil {
		return "", err
	}
	if value == nil {
		delete(o.Annotations, key)
	} else {
		o.Annotations[key] = *value
	}
	return o.ResourceVersion, nil
}

func (f *fakeSandboxes) SetConditions(_ context.Context, ref nodeapi.Sandbox, rv string, conditions []metav1.Condition) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, err := f.bump(ref, rv)
	if err != nil {
		return "", err
	}
	o.Conditions = conditions
	return o.ResourceVersion, nil
}

var ws1 = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}

func newReporter(t *testing.T) (*Reporter, *fakeRuntime, *fakeSandboxes, v1alpha1.ShimServiceClient) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	client := shimClient(t, path)
	startPod(t, client, "pod-1", "ctr-1")
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {
		ResourceVersion: "1",
		Annotations:     map[string]string{"keep": "me"},
		Conditions:      []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "DependenciesReady"}},
	}}}
	return NewReporter(shim, sandboxes, "https://10.0.0.5:7443", time.Hour, testLog()), rt, sandboxes, client
}

func guestCondition(t *testing.T, f *fakeSandboxes) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(f.objects[ws1].Conditions, ConditionGuestReady)
	require.NotNil(t, c)
	return c
}

func TestReporterWritesTheEndpointAndGuestReady(t *testing.T) {
	r, rt, sandboxes, _ := newReporter(t)
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1.4.0"},
		&v1alpha2.ProbeResult{Name: "http", Status: v1alpha2.ProbeStatus_PROBE_STATUS_PASSING})
	r.report(t.Context())

	obj := sandboxes.objects[ws1]
	assert.Equal(t, "https://10.0.0.5:7443", obj.Annotations[AnnotationNodeEndpoint])
	assert.Equal(t, "me", obj.Annotations["keep"], "another annotation stays")
	assert.NotNil(t, meta.FindStatusCondition(obj.Conditions, "Ready"), "another condition stays")
	c := guestCondition(t, sandboxes)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, ReasonGuestReady, c.Reason)
	since := c.LastTransitionTime

	writes := sandboxes.writes
	r.report(t.Context())
	assert.Equal(t, writes, sandboxes.writes, "an unchanged report is not written again")

	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1.4.0"},
		&v1alpha2.ProbeResult{Name: "http", Status: v1alpha2.ProbeStatus_PROBE_STATUS_FAILING, LastFailure: "connection refused"})
	r.now = func() time.Time { return time.Now().Add(time.Minute) }
	r.report(t.Context())
	c = guestCondition(t, sandboxes)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonProbeFailing, c.Reason)
	assert.Contains(t, c.Message, "http (connection refused)")
	assert.True(t, c.LastTransitionTime.After(since.Time), "a changed status moves the transition time")
}

func TestGuestReady(t *testing.T) {
	agent := &v1alpha2.GuestAgent{Version: "1"}
	for _, tc := range []struct {
		name   string
		m      *v1alpha2.Machine
		status metav1.ConditionStatus
		reason string
	}{
		{"running, no probes", &v1alpha2.Machine{State: v1alpha2.MachineState_MACHINE_STATE_RUNNING, GuestAgent: agent}, metav1.ConditionTrue, ReasonGuestReady},
		{"sleeping in memory", &v1alpha2.Machine{State: v1alpha2.MachineState_MACHINE_STATE_PAUSED, GuestAgent: agent}, metav1.ConditionTrue, ReasonGuestReady},
		{"agent silent", &v1alpha2.Machine{State: v1alpha2.MachineState_MACHINE_STATE_RUNNING}, metav1.ConditionUnknown, ReasonGuestAgentNotAnswered},
		{"probe pending", &v1alpha2.Machine{State: v1alpha2.MachineState_MACHINE_STATE_RUNNING, GuestAgent: agent, Probes: []*v1alpha2.ProbeResult{{Name: "p", Status: v1alpha2.ProbeStatus_PROBE_STATUS_UNKNOWN}}}, metav1.ConditionUnknown, ReasonProbePending},
		{"stopped", &v1alpha2.Machine{State: v1alpha2.MachineState_MACHINE_STATE_STOPPED, GuestAgent: agent}, metav1.ConditionFalse, ReasonVMNotRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, message := guestReady(tc.m)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.reason, reason)
			assert.NotEmpty(t, message)
		})
	}
}

func TestReporterWithdrawsWhenThePodLeaves(t *testing.T) {
	r, rt, sandboxes, client := newReporter(t)
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1"})
	r.report(t.Context())
	require.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint])

	deletePod(t, client, "pod-1", "ctr-1")
	r.report(t.Context())
	obj := sandboxes.objects[ws1]
	assert.NotContains(t, obj.Annotations, AnnotationNodeEndpoint)
	assert.Nil(t, meta.FindStatusCondition(obj.Conditions, ConditionGuestReady))
	assert.NotNil(t, meta.FindStatusCondition(obj.Conditions, "Ready"))
}

func TestReporterLeavesAnotherNodesEndpoint(t *testing.T) {
	r, rt, sandboxes, client := newReporter(t)
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1"})
	r.report(t.Context())
	// The Pod moved: another node wrote its endpoint and condition.
	sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint] = "https://10.0.0.6:7443"

	deletePod(t, client, "pod-1", "ctr-1")
	r.report(t.Context())
	obj := sandboxes.objects[ws1]
	assert.Equal(t, "https://10.0.0.6:7443", obj.Annotations[AnnotationNodeEndpoint])
	assert.NotNil(t, meta.FindStatusCondition(obj.Conditions, ConditionGuestReady))
}

func TestReporterRetriesAfterAConflict(t *testing.T) {
	r, rt, sandboxes, _ := newReporter(t)
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1"})
	real := sandboxes.objects[ws1]
	sandboxes.objects[ws1] = &SandboxObject{ResourceVersion: real.ResourceVersion, Annotations: real.Annotations, Conditions: real.Conditions}
	r.sandboxes = conflictOnce{fakeSandboxes: sandboxes}
	r.report(t.Context())
	assert.NotContains(t, sandboxes.objects[ws1].Annotations, AnnotationNodeEndpoint, "the conflicting write did not land")
	r.sandboxes = sandboxes
	r.report(t.Context())
	assert.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint], "the next pass writes it")
}

// conflictOnce refuses every annotation write as a conflict.
type conflictOnce struct{ *fakeSandboxes }

func (conflictOnce) SetAnnotation(context.Context, nodeapi.Sandbox, string, string, *string) (string, error) {
	return "", ErrSandboxConflict
}

// A Pod's VM leaves and the next Pod's VM, whose report is the same, comes
// before the withdrawal is finished: the withdrawal had taken the endpoint off
// and lost the conditions to another writer.
func TestReporterWritesAgainAfterAWithdrawalThatStoppedHalfway(t *testing.T) {
	r, rt, sandboxes, client := newReporter(t)
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1"})
	r.report(t.Context())
	require.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint])

	deletePod(t, client, "pod-1", "ctr-1")
	r.sandboxes = conflictOnConditions{fakeSandboxes: sandboxes}
	r.report(t.Context())
	require.NotContains(t, sandboxes.objects[ws1].Annotations, AnnotationNodeEndpoint, "the setup: the withdrawal took the endpoint off")

	startPod(t, client, "pod-2", "ctr-2")
	rt.setGuest("pod-2", &v1alpha2.GuestAgent{Version: "1"})
	r.sandboxes = sandboxes
	r.report(t.Context())
	assert.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint])
	assert.Equal(t, metav1.ConditionTrue, guestCondition(t, sandboxes).Status)
}

// conflictOnConditions refuses every write of the conditions as a conflict.
type conflictOnConditions struct{ *fakeSandboxes }

func (conflictOnConditions) SetConditions(context.Context, nodeapi.Sandbox, string, []metav1.Condition) (string, error) {
	return "", ErrSandboxConflict
}

func testLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// deletePod deletes the Pod's container, its VM gone, and its sandbox, as
// containerd does when the Pod leaves the node.
func deletePod(t *testing.T, api v1alpha1.ShimServiceClient, sandbox, id string) {
	t.Helper()
	ctx := t.Context()
	for _, c := range []string{id, sandbox} {
		_, err := api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: c, Signal: 9})
		require.NoError(t, err)
		_, err = api.Wait(ctx, &v1alpha1.WaitRequest{ContainerId: c})
		require.NoError(t, err)
		_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: c})
		require.NoError(t, err)
	}
}

// A node agent restarted after its Pod left the node, before it reported
// again, takes its report off the Sandbox: the records say it reported
// there. The control is the restart with the Pod still held, which keeps
// the report.
func TestReporterWithdrawsAfterARestartWhenThePodLeft(t *testing.T) {
	for name, left := range map[string]bool{"the Pod left": true, "the Pod stays": false} {
		t.Run(name, func(t *testing.T) {
			rt := newFakeRuntime()
			state := filepath.Join(t.TempDir(), "state.json")
			path, shim := serveShim(t, state, rt, rt.serve(t))
			client := shimClient(t, path)
			startPod(t, client, "pod-1", "ctr-1")
			sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {ResourceVersion: "1", Annotations: map[string]string{}}}}
			rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1"})
			NewReporter(shim, sandboxes, "https://10.0.0.5:7443", time.Hour, testLog()).report(t.Context())
			require.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint], "the setup: the report is written")
			if left {
				deletePod(t, client, "pod-1", "ctr-1")
			}

			// The restarted node agent: its records read back, its Reporter new.
			_, restarted := serveShim(t, state, rt, rt.serve(t))
			NewReporter(restarted, sandboxes, "https://10.0.0.5:7443", time.Hour, testLog()).report(t.Context())
			if left {
				assert.NotContains(t, sandboxes.objects[ws1].Annotations, AnnotationNodeEndpoint)
			} else {
				assert.Equal(t, "https://10.0.0.5:7443", sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint])
			}
		})
	}
}

// A VM the node would not restore says so on its Sandbox until it runs in the
// node's VMM again.
func TestReporterSaysAVMRunsInAReplacedVMM(t *testing.T) {
	r, rt, sandboxes, client := newReporter(t)
	replaced := func() *metav1.Condition {
		return meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, "mica.garam.sh/VMMReplaced")
	}
	rt.runIn("pod-1", fakeVMM)
	r.report(t.Context())
	assert.Nil(t, replaced(), "the control: a VM of the node's VMM")

	rt.runIn("pod-1", "1")
	r.report(t.Context())
	require.NotNil(t, replaced())
	assert.Equal(t, metav1.ConditionTrue, replaced().Status)
	assert.Equal(t, "it runs in firecracker 1 and the node restores a snapshot of 2 alone", replaced().Message)

	rt.runIn("pod-1", fakeVMM)
	r.report(t.Context())
	assert.Nil(t, replaced())

	rt.set(func() { rt.restoredVMMs = []string{"1"} })
	rt.runIn("pod-1", "1")
	r.report(t.Context())
	assert.Nil(t, replaced(), "the node holds the VMM of that version")
	rt.set(func() { rt.restoredVMMs = nil })

	rt.runIn("pod-1", "1")
	r.report(t.Context())
	require.NotNil(t, replaced())
	deletePod(t, client, "pod-1", "ctr-1")
	r.report(t.Context())
	assert.Nil(t, replaced(), "it goes with the Pod")
}

package node

import (
	"net/http"
	"path/filepath"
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

// testClock is a clock a test moves by hand.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock { return &testClock{at: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func sandboxesWithWs1() *fakeSandboxes {
	return &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{ws1: {ResourceVersion: "1", Annotations: map[string]string{}}}}
}

func TestPauseThroughTheNodeAPIWritesSleepAndWakeTakesItOff(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	rt.setGuest("pod-1", &v1alpha2.GuestAgent{Version: "1.4.0"})
	clock := newTestClock()
	shim.sleep.now = clock.now
	sandboxes := sandboxesWithWs1()
	r := NewReporter(shim, sandboxes, "https://10.0.0.5:7443", time.Hour, testLog())
	r.now = clock.now

	r.report(t.Context())
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep), "a running VM's Sandbox carries no Sleep")

	pausedAt := clock.now().Add(time.Minute)
	clock.advance(time.Minute)
	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-1"))
	clock.advance(5 * time.Second)
	r.report(t.Context())
	c := meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, ReasonPaused, c.Reason)
	assert.Equal(t, "paused through the node API by alice", c.Message)
	assert.True(t, c.LastTransitionTime.Time.Equal(pausedAt), "the transition time is when the VM was paused, not when it was reported")
	assert.Equal(t, metav1.ConditionTrue, guestCondition(t, sandboxes).Status, "a VM sleeping in memory is still ready")

	require.Equal(t, http.StatusOK, call(t, srv, "bob", sandboxPath+"/wake", "").StatusCode)
	r.report(t.Context())
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep), "a woken VM's Sandbox carries no Sleep")
	assert.NotNil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionGuestReady))
}

func TestReporterWritesSleepForAVMPausedByAnother(t *testing.T) {
	r, rt, sandboxes, _ := newReporter(t)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	r.report(t.Context())
	c := meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep)
	require.NotNil(t, c)
	assert.Equal(t, causeUnknown, c.Message)

	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	r.report(t.Context())
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep), "a VM resumed by another loses its Sleep")
}

func TestReporterWithdrawsSleepWhenThePodLeaves(t *testing.T) {
	r, rt, sandboxes, client := newReporter(t)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	r.report(t.Context())
	require.NotNil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep))

	deletePod(t, client, "pod-1", "ctr-1")
	r.report(t.Context())
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionSleep))
	assert.Nil(t, meta.FindStatusCondition(sandboxes.objects[ws1].Conditions, ConditionGuestReady))
}

func TestIdlePauserPausesAVMOnlyOnceItIsUnusedForTheIdleTime(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	clock := newTestClock()
	shim.sleep.now = clock.now
	p := NewIdlePauser(shim, 10*time.Minute, time.Hour, testLog())

	p.pass(t.Context())
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "a VM first seen counts as just used")

	machineID := "pod-1"
	done := shim.sleep.use(machineID)
	clock.advance(time.Hour)
	p.pass(t.Context())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state(machineID), "an open use keeps the VM running however long it lasts")

	done()
	clock.advance(9 * time.Minute)
	p.pass(t.Context())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state(machineID), "the idle time counts from the end of the last use")

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	clock.advance(9 * time.Minute)
	p.pass(t.Context())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state(machineID), "a node API call is a use")

	clock.advance(time.Minute)
	p.pass(t.Context())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state(machineID))
	asleep := shim.sleep.paused(machineID, "not this")
	assert.Equal(t, "no use for 10m0s", asleep.cause)
	assert.True(t, asleep.since.Equal(clock.now()))
}

// A use begun after the IdlePauser judged a VM idle, and before it paused
// it, keeps the VM running: the pause looks again holding the VM against
// any wake. The control is the same pass with no use begun, which pauses it.
func TestIdlePauserLooksAgainBeforeItPauses(t *testing.T) {
	for name, used := range map[string]bool{"a use begun meanwhile": true, "no use": false} {
		t.Run(name, func(t *testing.T) {
			_, rt, _, shim := newNodeAPIWith(t, cleanPods())
			clock := newTestClock()
			shim.sleep.now = clock.now
			shim.sleep.drop("pod-1") // the use that started the VM was on the real clock
			p := NewIdlePauser(shim, 10*time.Minute, time.Hour, testLog())
			p.pass(t.Context())
			clock.advance(time.Hour)

			unlock := shim.sleep.turning("pod-1")
			passed := make(chan struct{})
			go func() { defer close(passed); p.pass(t.Context()) }()
			time.Sleep(50 * time.Millisecond) // the pass has judged the VM idle and waits on it
			if used {
				defer shim.sleep.use("pod-1")()
			}
			unlock()
			<-passed
			want := v1alpha2.MachineState_MACHINE_STATE_PAUSED
			if used {
				want = v1alpha2.MachineState_MACHINE_STATE_RUNNING
			}
			assert.Equal(t, want, rt.state("pod-1"))
		})
	}
}

// A deleted container's VM leaves no entry in the sleepBook, with no
// IdlePauser running to forget it, and a use ending after the delete makes
// none.
func TestADeletedContainerLeavesNoSleepEntry(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	done := shim.sleep.use("pod-1")
	shim.sleep.mu.Lock()
	_, held := shim.sleep.vms["pod-1"]
	shim.sleep.mu.Unlock()
	require.True(t, held, "the setup: the VM has an entry")

	_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, api, "ctr-1", "")
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	done()
	shim.sleep.mu.Lock()
	defer shim.sleep.mu.Unlock()
	assert.NotContains(t, shim.sleep.vms, "ctr-1")
}

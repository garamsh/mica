package keeper

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/host/internal/onehost/signatures"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/lib/nodeapi"
)

var ws = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}

// host is one host: its store's directory and its micad outlive its Keeper.
type host struct {
	t     *testing.T
	dir   string
	vms   *fakeVMs
	store *store.Store
	trust *fakeTrust
	*Keeper
	stop func()
}

// fakeTrust is the host's trust policy, which allows every image but those it
// is told of.
type fakeTrust struct {
	mu       sync.Mutex
	refusals []admission.Refusal
	err      error
}

func (f *fakeTrust) Check(context.Context, *v1beta1.Sandbox) ([]admission.Refusal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refusals, f.err
}

func (f *fakeTrust) answers(err error, refusals ...admission.Refusal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusals, f.err = refusals, err
}

// oneHost answers a host that keeps the computer of pod.
func oneHost(t *testing.T, pod corev1.PodSpec) *host {
	t.Helper()
	h := newHost(t, pod)
	h.start()
	return h
}

// newHost is oneHost before its Keeper is started.
func newHost(t *testing.T, pod corev1.PodSpec) *host {
	t.Helper()
	h := &host{t: t, dir: filepath.Join(t.TempDir(), "sandboxes"), vms: newFakeVMs(), trust: &fakeTrust{}}
	h.open()
	h.put(pod)
	return h
}

func (h *host) open() {
	h.t.Helper()
	if h.store != nil {
		h.store.Close()
	}
	held, err := store.Open(h.dir)
	require.NoError(h.t, err)
	h.store, h.Keeper = held, New(held, h.vms, h.trust, slog.New(slog.DiscardHandler))
}

func (h *host) put(pod corev1.PodSpec) { h.putAs(pod, v1beta1.SandboxOperatingModeRunning) }

func (h *host) putAs(pod corev1.PodSpec, mode v1beta1.SandboxOperatingMode) {
	h.t.Helper()
	sandbox := &v1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: ws.Namespace, Name: ws.Name}}
	sandbox.Spec.OperatingMode = mode
	sandbox.Spec.PodTemplate.Spec = pod
	sandbox.Spec.PodTemplate.Spec.RuntimeClassName = new("mica")
	_, _, err := h.store.Put(sandbox, func(*v1beta1.Sandbox, bool) error { return nil })
	require.NoError(h.t, err)
	h.Nudge()
}

func (h *host) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.stop = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		h.Run(ctx)
	}()
}

// restart ends mica-host and starts it on what it left.
func (h *host) restart() {
	h.t.Helper()
	h.stop()
	h.open()
	h.start()
}

func (h *host) delete() {
	h.t.Helper()
	_, err := h.store.Delete(ws)
	require.NoError(h.t, err)
	h.Nudge()
}

func (h *host) condition(name v1beta1.ConditionType) *metav1.Condition {
	h.t.Helper()
	sandbox, err := h.store.Get(ws)
	require.NoError(h.t, err)
	return meta.FindStatusCondition(sandbox.Status.Conditions, string(name))
}

// gone answers whether nothing is left of the computer.
func (h *host) gone() bool {
	_, err := h.store.Get(ws)
	return errors.Is(err, node.ErrSandboxNotFound)
}

func rest(long time.Duration) {
	time.Sleep(long)
	synctest.Wait()
}

func container(name string) corev1.Container {
	return corev1.Container{Name: name, Image: "img@sha256:1"}
}

func sidecar(name string) corev1.Container {
	c := container(name)
	c.RestartPolicy = new(corev1.ContainerRestartPolicyAlways)
	return c
}

func TestRun_BringsTheContainersUpInTheirOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{
			InitContainers: []corev1.Container{container("first"), sidecar("beside"), container("second")},
			Containers:     []corev1.Container{container("ws"), container("db")},
		})
		defer func() { h.stop() }()
		rest(time.Millisecond)
		assert.Equal(t, []string{"make vm", "start vm", "make i0-0", "start i0-0"}, h.vms.taken())
		assert.Equal(t, "the init container first runs", h.condition(v1beta1.SandboxConditionReady).Message)

		h.vms.end("i0-0", 0)
		rest(lookEvery)
		assert.Equal(t, []string{"make i1-0", "start i1-0", "make i2-0", "start i2-0"}, h.vms.taken())
		h.restart()
		rest(time.Millisecond)
		assert.Empty(t, h.vms.taken(), "a Keeper started again takes up what runs")

		h.vms.end("i2-0", 0)
		rest(lookEvery)
		assert.Equal(t, []string{"make c0-0", "start c0-0", "make c1-0", "start c1-0"}, h.vms.taken())
		ready := h.condition(v1beta1.SandboxConditionReady)
		assert.Equal(t, metav1.ConditionTrue, ready.Status)
		assert.Empty(t, ready.Message)
		rest(time.Hour)
		assert.Empty(t, h.vms.taken())
	})
}

func TestRun_StartsAnEndedContainerAgainAsItsPodSays(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   corev1.RestartPolicy
		code     uint32
		again    bool
		finished string
	}{
		{"none said, well", "", 0, true, ""},
		{"Always, well", corev1.RestartPolicyAlways, 0, true, ""},
		{"OnFailure, well", corev1.RestartPolicyOnFailure, 0, false, v1beta1.SandboxReasonPodSucceeded},
		{"OnFailure, badly", corev1.RestartPolicyOnFailure, 3, true, ""},
		{"Never, well", corev1.RestartPolicyNever, 0, false, v1beta1.SandboxReasonPodSucceeded},
		{"Never, badly", corev1.RestartPolicyNever, 3, false, v1beta1.SandboxReasonPodFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := oneHost(t, corev1.PodSpec{RestartPolicy: tc.policy, Containers: []corev1.Container{container("ws")}})
				defer func() { h.stop() }()
				rest(time.Minute)
				h.vms.taken()
				h.vms.end("c0-0", tc.code)
				rest(lookEvery)
				finished := h.condition(v1beta1.SandboxConditionFinished)
				if tc.again {
					assert.Equal(t, []string{"delete c0-0", "make c0-1", "start c0-1"}, h.vms.taken())
					assert.Nil(t, finished)
					return
				}
				assert.Empty(t, h.vms.taken())
				require.NotNil(t, finished)
				assert.Equal(t, tc.finished, finished.Reason)
				assert.Equal(t, metav1.ConditionFalse, h.condition(v1beta1.SandboxConditionReady).Status)
				h.restart()
				rest(time.Hour)
				assert.Empty(t, h.vms.taken())
				assert.Equal(t, finished, h.condition(v1beta1.SandboxConditionFinished), "it finished once")
			})
		})
	}
}

func TestRun_AComputerWithOneContainerLeftIsNotFinished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{container("ws"), container("db")}})
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.end("c0-0", 1)
		rest(lookEvery)
		assert.Nil(t, h.condition(v1beta1.SandboxConditionFinished))
		assert.Equal(t, "the container ws ended with status 1", h.condition(v1beta1.SandboxConditionReady).Message)
		h.vms.end("c1-0", 0)
		rest(lookEvery)
		assert.Equal(t, v1beta1.SandboxReasonPodFailed, h.condition(v1beta1.SandboxConditionFinished).Reason)
	})
}

func TestRun_AnInitContainerThatFails(t *testing.T) {
	for policy, finished := range map[corev1.RestartPolicy]bool{corev1.RestartPolicyNever: true, corev1.RestartPolicyAlways: false, corev1.RestartPolicyOnFailure: false} {
		t.Run(string(policy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := oneHost(t, corev1.PodSpec{RestartPolicy: policy, InitContainers: []corev1.Container{container("first")}, Containers: []corev1.Container{container("ws")}})
				defer func() { h.stop() }()
				rest(time.Minute)
				h.vms.taken()
				h.vms.end("i0-0", 2)
				rest(lookEvery)
				if finished {
					assert.Empty(t, h.vms.taken())
					assert.Equal(t, v1beta1.SandboxReasonPodFailed, h.condition(v1beta1.SandboxConditionFinished).Reason)
					return
				}
				assert.Equal(t, []string{"delete i0-0", "make i0-1", "start i0-1"}, h.vms.taken())
				h.vms.end("i0-1", 0)
				rest(time.Minute)
				assert.Equal(t, []string{"make c0-0", "start c0-0"}, h.vms.taken())
			})
		})
	}
}

func TestRun_AVMThatEndedGoesOnWithItsContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyNever,
			InitContainers: []corev1.Container{container("first"), sidecar("beside")},
			Containers:     []corev1.Container{container("ws"), container("once")},
		})
		defer func() { h.stop() }()
		rest(time.Millisecond)
		h.vms.end("i0-0", 0)
		rest(time.Minute)
		h.vms.end("c1-0", 0)
		rest(time.Minute)
		h.vms.taken()
		h.vms.end("vm", 255)
		h.restart()
		rest(lookEvery)
		assert.Equal(t, []string{"start again vm", "start again i1-0", "start again c0-0"}, h.vms.taken(), "what had ended before its VM did stays ended")
		assert.Equal(t, map[string]bool{"vm": true, "i1-0": true, "c0-0": true}, h.vms.running())
	})
}

func TestRun_SuspendsAComputerUntilItIsToRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := corev1.PodSpec{Containers: []corev1.Container{container("ws")}}
		h := oneHost(t, pod)
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.taken()
		assert.Nil(t, h.condition(v1beta1.SandboxConditionSuspended))

		h.vms.hook(func(context.Context, string) error { return errors.New("no room on the disk") }, nil)
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		rest(time.Millisecond)
		suspended := h.condition(v1beta1.SandboxConditionSuspended)
		assert.Equal(t, metav1.ConditionFalse, suspended.Status, "its memory is not given back")
		assert.Contains(t, suspended.Message, "no room on the disk")

		h.vms.hook(nil, nil)
		rest(time.Hour)
		assert.Equal(t, []string{"suspend vm"}, h.vms.taken())
		suspended = h.condition(v1beta1.SandboxConditionSuspended)
		assert.Equal(t, metav1.ConditionTrue, suspended.Status)
		ready := h.condition(v1beta1.SandboxConditionReady)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, v1beta1.SandboxReasonSuspended, ready.Reason)

		h.restart()
		rest(time.Hour)
		assert.Empty(t, h.vms.taken(), "a Keeper started again leaves it asleep")

		h.trust.answers(nil, unsigned)
		h.put(pod)
		rest(time.Hour)
		assert.Empty(t, h.vms.taken(), "the policy is asked before it is woken")
		h.waits(unsigned.String())
		h.trust.answers(nil)
		rest(time.Hour)
		assert.Equal(t, []string{"resume vm"}, h.vms.taken())
		assert.Nil(t, h.condition(v1beta1.SandboxConditionSuspended))
		assert.Equal(t, metav1.ConditionTrue, h.condition(v1beta1.SandboxConditionReady).Status)
	})
}

func TestRun_WakesAComputerWhoseWakeWasCutShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := corev1.PodSpec{Containers: []corev1.Container{container("ws")}}
		h := oneHost(t, pod)
		defer func() { h.stop() }()
		rest(time.Minute)
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		rest(time.Minute)
		h.stop()
		h.vms.taken()
		h.vms.unhold()
		h.put(pod)
		h.open()
		h.start()
		rest(time.Hour)
		assert.Equal(t, []string{"resume vm"}, h.vms.taken())
		assert.Equal(t, metav1.ConditionTrue, h.condition(v1beta1.SandboxConditionReady).Status)
		assert.Nil(t, h.condition(v1beta1.SandboxConditionSuspended))

		h.stop()
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		h.open()
		h.start()
		rest(time.Hour)
		h.stop()
		h.vms.taken()
		h.vms.unhold()
		h.open()
		h.start()
		rest(time.Hour)
		assert.Equal(t, []string{"suspend vm"}, h.vms.taken(), "one that is suspended again is held again")
	})
}

func TestRun_TurnsAComputerAsOftenAsItIsAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := corev1.PodSpec{Containers: []corev1.Container{container("ws")}}
		h := oneHost(t, pod)
		defer func() { h.stop() }()
		rest(time.Minute)
		for range 10 {
			h.vms.taken()
			h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
			rest(lookEvery)
			h.put(pod)
			rest(lookEvery)
			require.Equal(t, []string{"suspend vm", "resume vm"}, h.vms.taken())
		}
	})
}

func TestRun_StartsNothingOfASuspendedComputer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := corev1.PodSpec{Containers: []corev1.Container{container("ws")}}
		h := newHost(t, pod)
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		h.start()
		defer func() { h.stop() }()
		rest(time.Hour)
		assert.Empty(t, h.vms.taken(), "one that never ran")
		assert.Equal(t, metav1.ConditionTrue, h.condition(v1beta1.SandboxConditionSuspended).Status)

		h.put(pod)
		rest(time.Minute)
		h.vms.taken()
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		rest(time.Minute)
		h.vms.end("vm", 255)
		rest(time.Hour)
		assert.Equal(t, []string{"suspend vm"}, h.vms.taken(), "one whose VM ended")
		h.put(pod)
		rest(time.Hour)
		assert.Equal(t, []string{"start again vm", "start again c0-0"}, h.vms.taken())
	})
}

func TestRun_DeletesASuspendedComputerWithoutWakingIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := corev1.PodSpec{Containers: []corev1.Container{container("ws")}}
		h := oneHost(t, pod)
		defer func() { h.stop() }()
		rest(time.Minute)
		h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
		rest(time.Minute)
		h.vms.taken()
		h.delete()
		rest(defaultGrace / 2)
		assert.Equal(t, []string{"signal vm 9", "delete c0-0", "delete vm"}, h.vms.taken(), "its containers are not told to end")
		assert.True(t, h.gone())
	})
}

func TestRun_RestsBetweenTriesOfWhatKeepsEnding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		starts := 0
		h.vms.after = func(call string) {
			if call[:5] == "start" && call != "start vm" {
				starts++
				h.vms.end(call[6:], 1)
			}
		}
		h.start()
		defer func() { h.stop() }()
		rest(12 * time.Hour)
		assert.Greater(t, starts, 140, "it is tried for as long as it is wanted")
		assert.Less(t, starts, 160)
		assert.Equal(t, metav1.ConditionFalse, h.condition(v1beta1.SandboxConditionReady).Status)

		h.vms.hook(nil, nil)
		rest(time.Hour)
		h.vms.taken()
		for range 2 {
			for name := range h.vms.running() {
				if name != "vm" {
					h.vms.end(name, 1)
				}
			}
			rest(2 * lookEvery)
			assert.Len(t, h.vms.taken(), 3, "one that ran long is made anew at once, and the count starts again")
		}
	})
}

func TestRun_SaysWhatStandsInTheWayAndGoesOnWithoutIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		calls := []string{"make vm", "start vm", "start c0-0"}
		refuse := func(broken []string) func(context.Context, string) error {
			return func(_ context.Context, call string) error {
				if slices.Contains(broken, call) {
					return refused("no %s now", call)
				}
				return nil
			}
		}
		h.vms.before = refuse(calls)
		h.start()
		defer func() { h.stop() }()
		for i, call := range calls {
			rest(time.Hour)
			ready := h.condition(v1beta1.SandboxConditionReady)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Contains(t, ready.Message, "no "+call+" now")
			h.vms.hook(refuse(calls[i+1:]), nil)
		}
		rest(time.Hour)
		assert.Equal(t, metav1.ConditionTrue, h.condition(v1beta1.SandboxConditionReady).Status)
		assert.Equal(t, map[string]bool{"vm": true, "c0-0": true}, h.vms.running())
	})
}

var unsigned = admission.Refusal{Field: "spec.podTemplate.spec.containers[0].image", Reason: "a signature is required, and the image has none"}

// waits asserts that the Sandbox is kept, and not ready because of why.
func (h *host) waits(why string) {
	h.t.Helper()
	ready := h.condition(v1beta1.SandboxConditionReady)
	assert.Equal(h.t, metav1.ConditionFalse, ready.Status)
	assert.Contains(h.t, ready.Message, why)
}

func TestRun_MakesNoComputerThatThePolicyRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		h.trust.answers(nil, unsigned)
		h.start()
		defer func() { h.stop() }()
		rest(time.Hour)
		assert.Empty(t, h.vms.taken())
		h.waits(unsigned.String())
		h.trust.answers(errors.New("the registry is away"))
		rest(time.Hour)
		assert.Empty(t, h.vms.taken())
		h.waits("the registry is away")
		h.trust.answers(nil)
		rest(time.Hour)
		assert.Equal(t, []string{"make vm", "start vm", "make c0-0", "start c0-0"}, h.vms.taken())
	})
}

func TestRun_HoldsAKeptComputerToThePolicyOfNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.taken()

		h.trust.answers(nil, unsigned)
		h.restart()
		rest(time.Hour)
		assert.Equal(t, []string{"stop vm"}, h.vms.taken(), "it is stopped, and nothing of it is deleted")
		h.waits(unsigned.String())

		h.trust.answers(nil)
		rest(time.Hour)
		assert.Equal(t, []string{"start again vm", "start again c0-0"}, h.vms.taken(), "it goes on with what it wrote")

		missing := &signatures.MissingError{Missing: []admission.Refusal{unsigned}}
		h.trust.answers(missing)
		h.restart()
		rest(time.Hour)
		assert.Empty(t, h.vms.taken(), "what runs runs on without its registry's image")

		h.trust.answers(nil, unsigned)
		h.vms.end("vm", 255)
		rest(time.Hour)
		assert.Empty(t, h.vms.taken())
		h.waits(unsigned.String())
		h.delete()
		rest(time.Minute)
		assert.True(t, h.gone(), "one that is refused can be deleted")
	})
}

func TestRun_StartsNothingInARunningVMUntilTheSignaturesAreRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.taken()
		h.trust.answers(errors.New("the registry is away"))
		h.restart()
		rest(time.Minute)
		ready := h.condition(v1beta1.SandboxConditionReady)
		assert.Equal(t, metav1.ConditionTrue, ready.Status, "what runs runs on")
		assert.Contains(t, ready.Message, "the registry is away")
		h.vms.end("c0-0", 1)
		rest(time.Hour)
		assert.Empty(t, h.vms.taken())
		h.waits("the registry is away")
		h.trust.answers(nil)
		rest(time.Hour)
		assert.Equal(t, []string{"delete c0-0", "make c0-1", "start c0-1"}, h.vms.taken())
	})
}

func TestRun_MakesAnewWhatDidNotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		refusedOnce := map[string]error{"start vm": refused("no memory"), "start c0-0": status.Error(codes.NotFound, "the VM has no such container")}
		h.vms.before = func(_ context.Context, call string) error {
			err := refusedOnce[call]
			delete(refusedOnce, call)
			return err
		}
		h.start()
		defer func() { h.stop() }()
		rest(time.Minute)
		assert.Equal(t, []string{
			"make vm", "signal vm 9", "delete vm", "make vm", "start vm",
			"make c0-0", "signal c0-0 9", "delete c0-0", "make c0-0", "start c0-0",
		}, h.vms.taken())
	})
}

func TestRun_DeletesAComputerInItsGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{
			TerminationGracePeriodSeconds: new(int64(20)),
			InitContainers:                []corev1.Container{sidecar("beside")},
			Containers:                    []corev1.Container{container("ws"), container("deaf")},
		})
		h.vms.deaf["deaf"] = true
		h.start()
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.taken()
		h.delete()
		rest(10 * time.Second)
		assert.ElementsMatch(t, []string{"signal c0-0 15", "signal c1-0 15"}, h.vms.taken(), "once each, and no sidecar while another runs")
		h.vms.end("c1-0", 0)
		rest(deleteEvery * 3)
		calls := h.vms.taken()
		require.Len(t, calls, 6)
		assert.Equal(t, []string{"signal i0-0 15", "signal vm 9"}, calls[:2])
		assert.Equal(t, "delete vm", calls[5])
		assert.True(t, h.gone())
	})
}

func TestRun_StopsWhatOutlastsTheGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("deaf")}})
		h.vms.deaf["deaf"] = true
		h.start()
		defer func() { h.stop() }()
		rest(time.Minute)
		h.delete()
		rest(defaultGrace - 2*time.Second)
		assert.False(t, h.gone())
		rest(3 * time.Second)
		assert.True(t, h.gone())
		assert.Empty(t, h.vms.running())
	})
}

func TestRun_DeletesAComputerWhoseImageIsStillPulled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		h.vms.before = func(ctx context.Context, call string) error {
			if call == "make vm" {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		h.start()
		defer func() { h.stop() }()
		rest(time.Hour)
		h.delete()
		rest(time.Second)
		assert.True(t, h.gone())
		assert.Equal(t, []string{"delete vm"}, h.vms.taken(), "the VM is asked for even where no record names it")
	})
}

func TestRun_KeepsTheSandboxUntilItsVMIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := oneHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws")}})
		defer func() { h.stop() }()
		rest(time.Minute)
		h.vms.hook(func(_ context.Context, call string) error {
			if call == "delete vm" {
				return refused("not now")
			}
			return nil
		}, nil)
		h.delete()
		rest(time.Hour)
		assert.False(t, h.gone())
		h.vms.hook(nil, nil)
		h.restart()
		rest(time.Second)
		assert.True(t, h.gone())
	})
}

// endAt has the host end at the nth call, before it is done or after, and
// answers whether it has.
func (h *host) endAt(n int, done bool) func() bool {
	calls := 0
	end := func() bool {
		if calls++; calls != n {
			return false
		}
		go h.stop()
		synctest.Wait()
		return true
	}
	if done {
		h.vms.after = func(string) { end() }
	} else {
		h.vms.before = func(context.Context, string) error {
			if end() {
				return errors.New("mica-host ended")
			}
			return nil
		}
	}
	return func() bool { return calls >= n }
}

func TestRun_DeletesWhatAHostThatEndedLeftHalfMade(t *testing.T) {
	for _, done := range []bool{false, true} {
		for n := 1; n <= 6; n++ {
			synctest.Test(t, func(t *testing.T) {
				h := newHost(t, corev1.PodSpec{Containers: []corev1.Container{container("ws"), container("db")}})
				ended := h.endAt(n, done)
				h.start()
				defer func() { h.stop() }()
				rest(time.Minute)
				require.True(t, ended())
				h.stop()
				h.open()
				h.delete()
				h.start()
				rest(time.Minute)
				assert.True(t, h.gone(), "call %d, done %v", n, done)
				assert.Empty(t, h.vms.held, "call %d, done %v", n, done)
			})
		}
	}
}

// A mica-host that ends at any call, done or not, leaves what the next one
// brings to the same place.
func TestRun_EndedAtAnyCallGoesOn(t *testing.T) {
	pod := corev1.PodSpec{InitContainers: []corev1.Container{container("first"), sidecar("beside")}, Containers: []corev1.Container{container("ws")}}
	for _, done := range []bool{false, true} {
		for n := 1; ; n++ {
			reached := false
			synctest.Test(t, func(t *testing.T) {
				h := newHost(t, pod)
				ended := h.endAt(n, done)
				h.start()
				defer func() { h.stop() }()
				life := func(until time.Duration) {
					rest(until)
					if ended() && !reached {
						reached = true
						h.restart()
						rest(until)
					}
				}
				life(time.Minute)
				h.vms.end("i0-0", 0)
				life(time.Minute)
				h.vms.end("c0-0", 1)
				life(time.Minute)
				h.vms.end("vm", 255)
				life(time.Minute)
				h.putAs(pod, v1beta1.SandboxOperatingModeSuspended)
				life(time.Minute)
				h.put(pod)
				life(time.Minute)
				assert.Equal(t, map[string]bool{"vm": true, "i1-0": true, "c0-1": true}, h.vms.running(), "call %d, done %v", n, done)
				h.delete()
				life(time.Minute)
				assert.True(t, h.gone(), "call %d, done %v", n, done)
				assert.Empty(t, h.vms.held, "call %d, done %v", n, done)
			})
			if !reached || t.Failed() {
				assert.Greater(t, n, 20, "the host was ended at every call")
				break
			}
		}
	}
}

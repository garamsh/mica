package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/garamsh/mica/lib/nodeapi"
)

// testToken is the bearer token the fake node API takes.
const testToken = "bench-token"

// fakeSandbox is a Sandbox the fake cluster holds and the fake node runs: its object as created,
// its Pod's spec, and its VM's state as the node agent would hold it.
type fakeSandbox struct {
	object map[string]any
	pod    corev1.PodSpec
	// gets counts the Sandbox's reads; the node writes its endpoint on the second, as a Pod
	// takes a moment to land on a node.
	gets int
	// state is the VM's: "" not started, Running, Paused or NodeSnapshot. A start, a pause
	// and a move to the disk each happen on the next read that would see them.
	state      string
	diskReads  int
	resizeRead int
	// suspended is a Sandbox made Suspended: its Pod is gone and its annotation names the
	// snapshot its VM was kept in, until it is made Running.
	suspended bool
}

// fakeWorld is a fake API server holding Sandboxes and their Pods, and a fake node API and wake
// port running their VMs as the node agent does: a VM paused in memory moves to the disk on the
// Sandbox's next read, shrinking its Pod's memory request to 16Mi, and a wake from the disk grows it
// back, the resize in progress for one read of the Pod.
type fakeWorld struct {
	t         *testing.T
	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	deleted   []string
	node      *httptest.Server
	cluster   *httptest.Server
	wakePort  int
	firstByte int
	// unlistened is how many connections to the wake port are closed unanswered, as by a guest
	// that does not listen yet.
	unlistened int
	// resumes counts the Sandboxes made Running after Suspended.
	resumes int
	// keepPods keeps a Suspended Sandbox's Pod running, as the node agent does when its VM's
	// snapshot fails.
	keepPods bool
}

func newFakeWorld(t *testing.T) *fakeWorld {
	t.Helper()
	w := &fakeWorld{t: t, sandboxes: map[string]*fakeSandbox{}}
	w.cluster = httptest.NewServer(http.HandlerFunc(w.serveCluster))
	t.Cleanup(w.cluster.Close)
	mux := http.NewServeMux()
	mux.HandleFunc(nodeapi.CallWake.Method+" "+nodeapi.CallWake.Pattern, w.serveState(nodeapi.StateRunning))
	mux.HandleFunc(nodeapi.CallPause.Method+" "+nodeapi.CallPause.Pattern, w.serveState(nodeapi.StatePaused))
	mux.HandleFunc(nodeapi.CallExec.Method+" "+nodeapi.CallExec.Pattern, w.serveExec)
	w.node = httptest.NewTLSServer(mux)
	t.Cleanup(w.node.Close)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	w.wakePort = lis.Addr().(*net.TCPAddr).Port
	go w.serveWakePort(lis)
	return w
}

// backend returns a Sandbox backend on the fake world, in namespace bench.
func (w *fakeWorld) backend(t *testing.T, token string) *Sandbox {
	t.Helper()
	conf := &rest.Config{Host: w.cluster.URL}
	dyn, err := dynamic.NewForConfig(conf)
	require.NoError(t, err)
	core, err := corev1client.NewForConfig(conf)
	require.NoError(t, err)
	return NewSandbox(dyn, core, NewNodeAPI(w.node.Client(), token), "bench", "mica-light")
}

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(v)
}

func notFound(rw http.ResponseWriter) {
	writeJSON(rw, http.StatusNotFound, metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound,
	})
}

const sandboxesPath = "/apis/agents.x-k8s.io/v1beta1/namespaces/bench/sandboxes"

func (w *fakeWorld) serveCluster(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if name, ok := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/bench/pods/"); ok && r.Method == http.MethodGet {
		sb, ok := w.sandboxes[name]
		if !ok || sb.suspended {
			notFound(rw)
			return
		}
		writeJSON(rw, http.StatusOK, w.pod(name, sb))
		return
	}
	if r.URL.Path == sandboxesPath && r.Method == http.MethodPost {
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		name := obj["metadata"].(map[string]any)["name"].(string)
		sb := &fakeSandbox{object: obj}
		podSpec := obj["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(podSpec, &sb.pod); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		w.sandboxes[name] = sb
		writeJSON(rw, http.StatusCreated, obj)
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, sandboxesPath+"/")
	if !ok {
		http.Error(rw, "not served", http.StatusNotFound)
		return
	}
	sb, ok := w.sandboxes[name]
	if !ok {
		notFound(rw)
		return
	}
	switch r.Method {
	case http.MethodGet:
		sb.gets++
		meta := sb.object["metadata"].(map[string]any)
		switch {
		case sb.suspended:
			meta["annotations"] = map[string]any{annotationSuspendSnapshot: `{"snapshotId":"suspend-c1"}`}
		case sb.gets >= 2:
			meta["annotations"] = map[string]any{annotationNodeEndpoint: w.node.URL}
		default:
			delete(meta, "annotations")
		}
		if sb.state == string(nodeapi.StatePaused) {
			// The node agent's --disk-after passes between two reads.
			sb.diskReads++
			if sb.diskReads >= 2 {
				sb.state = reasonNodeSnapshot
				w.setMemory(sb, resource.MustParse("16Mi"))
			}
		}
		if sb.state == string(nodeapi.StatePaused) || sb.state == reasonNodeSnapshot {
			sb.object["status"] = map[string]any{"conditions": []any{map[string]any{
				"type": conditionSleep, "status": "True", "reason": sb.state, "message": "test", "lastTransitionTime": "2026-12-17T00:00:00Z",
			}}}
		} else {
			delete(sb.object, "status")
		}
		writeJSON(rw, http.StatusOK, sb.object)
	case http.MethodPatch:
		var patch struct {
			Spec struct {
				OperatingMode string `json:"operatingMode"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || r.Header.Get("Content-Type") != "application/merge-patch+json" {
			http.Error(rw, "not a merge patch of spec.operatingMode", http.StatusBadRequest)
			return
		}
		switch patch.Spec.OperatingMode {
		case "Suspended":
			if !w.keepPods {
				sb.suspended, sb.state = true, ""
			}
		case "Running":
			if sb.suspended {
				w.resumes++
			}
			// The new Pod lands on the node a moment later, as a created one does.
			sb.suspended, sb.gets = false, 0
		}
		writeJSON(rw, http.StatusOK, sb.object)
	case http.MethodDelete:
		delete(w.sandboxes, name)
		w.deleted = append(w.deleted, name)
		writeJSON(rw, http.StatusOK, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
	default:
		http.Error(rw, "not served", http.StatusMethodNotAllowed)
	}
}

// pod answers the Sandbox's Pod, a grow in progress for the first read after a wake from the disk.
func (w *fakeWorld) pod(name string, sb *fakeSandbox) *corev1.Pod {
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "bench"},
		Spec:       sb.pod,
	}
	if sb.resizeRead > 0 {
		sb.resizeRead--
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue}}
	}
	return pod
}

func (w *fakeWorld) setMemory(sb *fakeSandbox, q resource.Quantity) {
	sb.pod.Containers[0].Resources.Requests[corev1.ResourceMemory] = q
}

// sandboxOf answers the Sandbox a node API call names, or answers the call with its problem.
func (w *fakeWorld) sandboxOf(rw http.ResponseWriter, r *http.Request) (*fakeSandbox, bool) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		nodeapi.WriteProblem(rw, nodeapi.NewProblem(nodeapi.ProblemUnauthenticated, "", ""), r.Header.Get("Authorization") != "")
		return nil, false
	}
	sb, ok := w.sandboxes[r.PathValue("name")]
	if !ok || r.PathValue("namespace") != "bench" {
		nodeapi.WriteProblem(rw, nodeapi.NewProblem(nodeapi.ProblemSandboxNotFound, "", ""), true)
		return nil, false
	}
	return sb, true
}

func (w *fakeWorld) serveState(to nodeapi.State) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		sb, ok := w.sandboxOf(rw, r)
		if !ok {
			return
		}
		if to == nodeapi.StateRunning {
			w.wake(sb)
		} else {
			sb.state = string(nodeapi.StatePaused)
			sb.diskReads = 0
		}
		writeJSON(rw, http.StatusOK, nodeapi.StateResponse{State: to})
	}
}

// wake runs the VM, growing its Pod's memory back after a wake from the disk.
func (w *fakeWorld) wake(sb *fakeSandbox) {
	if sb.state == reasonNodeSnapshot {
		w.setMemory(sb, sb.pod.Containers[0].Resources.Limits[corev1.ResourceMemory])
		sb.resizeRead = 1
	}
	sb.state = string(nodeapi.StateRunning)
}

// serveExec answers an exec of a running VM with exit 0. A VM not started starts on its first
// exec, which is refused, as one whose Pod is still coming up is; a paused one is refused.
func (w *fakeWorld) serveExec(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sb, ok := w.sandboxOf(rw, r)
	if !ok {
		return
	}
	var req nodeapi.ExecRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Validate() != nil {
		nodeapi.WriteProblem(rw, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "", ""), true)
		return
	}
	if sb.state != string(nodeapi.StateRunning) {
		if sb.state == "" {
			sb.state = string(nodeapi.StateRunning)
		}
		nodeapi.WriteProblem(rw, nodeapi.NewProblem(nodeapi.ProblemSandboxNotRunning, "", ""), true)
		return
	}
	rw.Header().Set("Content-Type", nodeapi.ExecContentType)
	enc := json.NewEncoder(rw)
	_ = enc.Encode(nodeapi.ExecEvent{Stream: nodeapi.StreamStdout, Data: []byte("ok\n")})
	_ = enc.Encode(nodeapi.ExecEvent{Exit: &nodeapi.ExecExit{Code: 0}})
}

// serveWakePort wakes the paused VM of the one Sandbox made with the wake port on each connection,
// then answers its request.
func (w *fakeWorld) serveWakePort(lis net.Listener) {
	for {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
				return
			}
			w.mu.Lock()
			if w.unlistened > 0 {
				w.unlistened--
				w.mu.Unlock()
				return
			}
			for _, sb := range w.sandboxes {
				annotations, _ := sb.object["spec"].(map[string]any)["podTemplate"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
				if annotations[annotationWakePorts] == strconv.Itoa(w.wakePort)+":8080" {
					w.wake(sb)
					w.firstByte++
				}
			}
			w.mu.Unlock()
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		}()
	}
}

func (w *fakeWorld) deletedNames() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.deleted...)
}

func TestSandbox_RunColdAndResume(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)

	cold := RunCold(t.Context(), b, testSpec(), 2)
	require.Equal(t, 2, cold.Runs, "errors: %v", cold.Errors)
	requireStatsFilled(t, cold)

	resume := RunResume(t.Context(), b, testSpec(), 3)
	require.Equal(t, 3, resume.Runs, "errors: %v", resume.Errors)
	require.Zero(t, resume.Failed)
	requireStatsFilled(t, resume)
	require.Equal(t, []string{"bench-1", "bench-2", resumeName}, w.deletedNames())
}

func TestSandbox_CreateAsksForTheSpec(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)
	spec := testSpec()
	spec.WakePort = strconv.Itoa(w.wakePort) + ":8080"

	require.NoError(t, b.Create(t.Context(), "made", spec))

	w.mu.Lock()
	defer w.mu.Unlock()
	sb := w.sandboxes["made"]
	require.NotNil(t, sb)
	require.Equal(t, map[string]any{"app.kubernetes.io/name": "mica-bench"}, sb.object["metadata"].(map[string]any)["labels"])
	require.Equal(t, map[string]any{annotationWakePorts: spec.WakePort},
		sb.object["spec"].(map[string]any)["podTemplate"].(map[string]any)["metadata"].(map[string]any)["annotations"])
	require.Equal(t, "mica-light", *sb.pod.RuntimeClassName)
	require.False(t, *sb.pod.AutomountServiceAccountToken)
	require.Len(t, sb.pod.Containers, 1)
	c := sb.pod.Containers[0]
	require.Equal(t, containerName, c.Name)
	require.Equal(t, spec.Image, c.Image)
	want := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")}
	for name, q := range want {
		require.Zero(t, q.Cmp(c.Resources.Requests[name]), "the request of %s", name)
		require.Zero(t, q.Cmp(c.Resources.Limits[name]), "the limit of %s", name)
	}
}

func TestSandbox_RunDisk(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)

	sc := RunDisk(t.Context(), b, testSpec(), 2)

	require.Equal(t, 2, sc.Runs, "errors: %v", sc.Errors)
	require.Zero(t, sc.Failed)
	requireStatsFilled(t, &sc.Scenario)
	require.Equal(t, 2, sc.MemoryRestored, "memory errors: %v", sc.MemoryErrors)
	require.Empty(t, sc.MemoryErrors)
	require.Equal(t, []string{diskName}, w.deletedNames())

	data, err := json.Marshal(Report{Disk: sc})
	require.NoError(t, err)
	var decoded struct {
		Disk map[string]any `json:"disk"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	for _, field := range []string{"runs", "failed", "p50_ms", "p95_ms", "run_ms", "memory_restored"} {
		require.Contains(t, decoded.Disk, field, "the report names the field %s", field)
	}
}

func TestSandbox_RunSuspend(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)

	sc := RunSuspend(t.Context(), b, testSpec(), 2)

	require.Equal(t, 2, sc.Runs, "errors: %v", sc.Errors)
	require.Zero(t, sc.Failed)
	requireStatsFilled(t, sc)
	require.Equal(t, []string{suspendName}, w.deletedNames())
	data, err := json.Marshal(Report{Suspend: sc})
	require.NoError(t, err)
	require.Contains(t, string(data), `"suspend":{`)
}

// A Sandbox whose Pod does not end, as when the node agent refuses to end it without its VM's
// snapshot, fails the round rather than timing a Pod that never left.
func TestSandbox_SuspendWaitsForThePodToEnd(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)
	w.keepPods = true
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	sc := RunSuspend(ctx, b, testSpec(), 1)

	// TestSandbox_RunSuspend is the control: the same round, with the Pod ending, is timed.
	require.Zero(t, sc.Runs)
	require.Equal(t, 1, sc.Failed)
	require.Contains(t, sc.Errors[0], "suspend "+suspendName)
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Zero(t, w.resumes, "the Sandbox is not made Running while its Pod runs")
}

func TestMemoryHeld(t *testing.T) {
	want := resource.MustParse("256Mi")
	pod := func(spec, status string, conditions ...corev1.PodConditionType) *corev1.Pod {
		p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: containerName, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(spec)}},
		}}}}
		if status != "" {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, Resources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(status)},
			}}}
		}
		for _, c := range conditions {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: c, Status: corev1.ConditionTrue, Reason: "Deferred"})
		}
		return p
	}
	tests := []struct {
		name    string
		pod     *corev1.Pod
		wantErr string
	}{
		{"restored", pod("256Mi", "256Mi"), ""},
		{"no status reported", pod("256Mi", ""), ""},
		{"still shrunk", pod("16Mi", "16Mi"), "requests 16Mi"},
		{"the kubelet has not applied it", pod("256Mi", "16Mi"), "the kubelet holds 16Mi"},
		{"pending", pod("256Mi", "16Mi", corev1.PodResizePending), "PodResizePending"},
		{"in progress", pod("256Mi", "256Mi", corev1.PodResizeInProgress), "PodResizeInProgress"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := memoryHeld(tt.pod, want)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSandbox_RunTraffic(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)
	spec := testSpec()
	spec.WakePort = strconv.Itoa(w.wakePort) + ":8080"

	sc := RunTraffic(t.Context(), b, spec, 3)

	require.Equal(t, 3, sc.Runs, "errors: %v", sc.Errors)
	require.Zero(t, sc.Failed)
	requireStatsFilled(t, sc)
	w.mu.Lock()
	require.Equal(t, 4, w.firstByte, "one answer before the first round, then one for each round's wake")
	w.mu.Unlock()
	require.Equal(t, []string{trafficName}, w.deletedNames())
}

func TestSandbox_RunTrafficWaitsForTheGuestPortBeforeItsFirstRound(t *testing.T) {
	w := newFakeWorld(t)
	w.unlistened = 2
	b := w.backend(t, testToken)
	spec := testSpec()
	spec.WakePort = strconv.Itoa(w.wakePort) + ":8080"

	sc := RunTraffic(t.Context(), b, spec, 3)

	require.Equal(t, 3, sc.Runs, "errors: %v", sc.Errors)
	require.Zero(t, sc.Failed)
}

func TestSandbox_TrafficNeedsAWakePort(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, testToken)

	sc := RunTraffic(t.Context(), b, testSpec(), 1)

	require.Zero(t, sc.Runs)
	require.Equal(t, 1, sc.Failed)
	require.Contains(t, sc.Errors[0], "not made with a wake port")
}

func TestNodeAPI_AnswersAProblemAsAnError(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, "wrong")
	require.NoError(t, b.Create(t.Context(), "made", testSpec()))
	for range 2 {
		// The second read finds the endpoint the node wrote.
		_, _ = b.endpoint(t.Context(), "made")
	}

	err := b.Sleep(t.Context(), "made")

	var problem *ProblemError
	require.True(t, errors.As(err, &problem), "%v", err)
	require.Equal(t, http.StatusUnauthorized, problem.Problem.Status)
	require.Equal(t, nodeapi.ActionPause, problem.Action)
}

func TestParseWakePort(t *testing.T) {
	port, err := ParseWakePort("30080:8080")
	require.NoError(t, err)
	require.Equal(t, 30080, port)
	for _, bad := range []string{"", "30080", "30080:", "a:8080", "0:8080", "30080:65536"} {
		_, err := ParseWakePort(bad)
		require.Error(t, err, "%q", bad)
	}
}

func TestNodeAPI_KeepsTheTokenFromAnEndpointThatIsNotHTTPS(t *testing.T) {
	asked := 0
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked++ }))
	t.Cleanup(plain.Close)
	node := NewNodeAPI(plain.Client(), testToken)

	_, err := node.Pause(t.Context(), plain.URL, nodeapi.Sandbox{Namespace: "bench", Name: "made"})

	require.ErrorIs(t, err, errTokenNotHTTPS)
	require.True(t, permanent(err))
	require.Zero(t, asked, "the call is not made")
}

func TestSandbox_FirstResponseStopsOnARefusal(t *testing.T) {
	w := newFakeWorld(t)
	b := w.backend(t, "wrong")
	require.NoError(t, b.Create(t.Context(), "made", testSpec()))

	start := time.Now()
	err := b.FirstResponse(t.Context(), "made")

	var problem *ProblemError
	require.True(t, errors.As(err, &problem), "%v", err)
	require.Equal(t, http.StatusUnauthorized, problem.Problem.Status)
	require.Less(t, time.Since(start), waitCap/10, "a 401 is not retried until waitCap passes")
}

func TestPermanent(t *testing.T) {
	problem := func(status int) error {
		return fmt.Errorf("exec: %w", &ProblemError{Problem: nodeapi.Problem{Status: status}})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"a plain error", errors.New("the Sandbox has no node endpoint yet"), false},
		{"401", problem(http.StatusUnauthorized), true},
		{"403", problem(http.StatusForbidden), true},
		{"400", problem(http.StatusBadRequest), true},
		{"404 while the node does not hold it yet", problem(http.StatusNotFound), false},
		{"409 while its VM is not running yet", problem(http.StatusConflict), false},
		{"429", problem(http.StatusTooManyRequests), false},
		{"503", problem(http.StatusServiceUnavailable), false},
		{"a 403 with no problem document", &StatusError{Status: http.StatusForbidden}, true},
		{"a 502 with no problem document", &StatusError{Status: http.StatusBadGateway}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, permanent(tc.err))
		})
	}
}

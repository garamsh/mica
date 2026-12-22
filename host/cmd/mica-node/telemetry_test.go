package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/metrics"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// catalogueRow is the start of a row of the node agent's catalogue: the instrument's OpenTelemetry
// name and the name of its Prometheus family.
var catalogueRow = regexp.MustCompile("^\\| `([^`]+)` \\| `([^`]+)` \\|")

// catalogueHeading is the heading of the node agent's catalogue in workspace.md.
const catalogueHeading = "### The node agent's telemetry"

// catalogue reads the table under catalogueHeading, OpenTelemetry name to Prometheus name.
func catalogue(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "workspace.md"))
	require.NoError(t, err)
	out := map[string]string{}
	in := false
	for l := range strings.SplitSeq(string(b), "\n") {
		switch {
		case l == catalogueHeading:
			in = true
		case in && strings.HasPrefix(l, "#"):
			in = false
		case in:
			if m := catalogueRow.FindStringSubmatch(l); m != nil {
				out[m[1]] = m[2]
			}
		}
	}
	require.NotEmpty(t, out, "workspace.md has no table under %q", catalogueHeading)
	return out
}

// scrape reads the families addr serves at /metrics, name to their sample lines.
// fetchMetrics reads the metrics endpoint at addr once, and reports whether it answered.
func fetchMetrics(addr string) (string, bool) {
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err == nil && resp.StatusCode == http.StatusOK
}

func scrape(t *testing.T, addr string) map[string][]string {
	t.Helper()
	var body string
	require.Eventually(t, func() bool {
		var ok bool
		body, ok = fetchMetrics(addr)
		return ok
	}, 5*time.Second, 20*time.Millisecond)
	out := map[string][]string{}
	for l := range strings.SplitSeq(body, "\n") {
		if name, ok := strings.CutPrefix(l, "# TYPE "); ok {
			out[strings.Fields(name)[0]] = nil
			continue
		}
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		for family := range out {
			if strings.HasPrefix(l, family) {
				out[family] = append(out[family], l)
			}
		}
	}
	return out
}

// owned reports whether a family is one the catalogue covers: the node agent's own, and the calls
// of the APIs it serves and calls. The Go runtime, process and target_info families are not
// catalogued.
func owned(family string) bool {
	return strings.HasPrefix(family, "mica_node_") || strings.HasPrefix(family, "rpc_") || strings.HasPrefix(family, "http_")
}

// fakeRuntime is a micad that holds Machines by state and answers only what a wake, a pause and a
// move to the node's disk ask: inspect, pause, resume, snapshot, stop and delete.
type fakeRuntime struct {
	v1alpha2.UnimplementedRuntimeServiceServer
	mu     sync.Mutex
	states map[string]v1alpha2.MachineState
}

func (f *fakeRuntime) InspectMachine(_ context.Context, req *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.states[req.GetMachineId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such Machine")
	}
	return &v1alpha2.InspectMachineResponse{Machine: &v1alpha2.Machine{Id: req.GetMachineId(), State: s}}, nil
}

func (f *fakeRuntime) set(id string, from, to v1alpha2.MachineState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states[id] != from {
		return status.Errorf(codes.FailedPrecondition, "the Machine is %s", f.states[id])
	}
	f.states[id] = to
	return nil
}

func (f *fakeRuntime) PauseMachine(_ context.Context, req *v1alpha2.PauseMachineRequest) (*v1alpha2.PauseMachineResponse, error) {
	return &v1alpha2.PauseMachineResponse{}, f.set(req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_RUNNING, v1alpha2.MachineState_MACHINE_STATE_PAUSED)
}

func (f *fakeRuntime) ResumeMachine(_ context.Context, req *v1alpha2.ResumeMachineRequest) (*v1alpha2.ResumeMachineResponse, error) {
	return &v1alpha2.ResumeMachineResponse{}, f.set(req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_PAUSED, v1alpha2.MachineState_MACHINE_STATE_RUNNING)
}

func (f *fakeRuntime) SnapshotMachine(_ context.Context, req *v1alpha2.SnapshotMachineRequest) (*v1alpha2.SnapshotMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states[req.GetMachineId()] != v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the Machine is not paused")
	}
	return &v1alpha2.SnapshotMachineResponse{SnapshotId: req.GetSnapshotId(), Digest: "sha256:" + strings.Repeat("0", 64)}, nil
}

func (f *fakeRuntime) StopMachine(_ context.Context, req *v1alpha2.StopMachineRequest) (*v1alpha2.StopMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.states[req.GetMachineId()]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no such Machine")
	}
	f.states[req.GetMachineId()] = v1alpha2.MachineState_MACHINE_STATE_STOPPED
	return &v1alpha2.StopMachineResponse{}, nil
}

func (f *fakeRuntime) DeleteMachine(_ context.Context, req *v1alpha2.DeleteMachineRequest) (*v1alpha2.DeleteMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.states, req.GetMachineId())
	return &v1alpha2.DeleteMachineResponse{}, nil
}

// gone reports whether the Machine id was deleted.
func (f *fakeRuntime) gone(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.states[id]
	return !ok
}

// serveUnix serves srv on a Unix socket in a directory of its own and answers the socket's path.
func serveUnix(t *testing.T, srv *grpc.Server) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mica-node-telemetry")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return path
}

// heldRecords is a state file of a Pod the node agent holds, ns/workspace, whose VM is the
// running Machine m.
const heldRecords = `{"version":2,"nextPid":4194305,"containers":{
"pod":{"id":"pod","kind":"sandbox","sandboxId":"pod","handler":"mica-light","bundle":"/b/pod","pod":{"namespace":"ns","name":"workspace","uid":"u"},"machineId":"m","process":{"pid":4194304,"status":"running","stdio":{}}},
"vm":{"id":"vm","kind":"container","sandboxId":"pod","handler":"mica-light","bundle":"/b/vm","name":"vm","kubernetesName":"ws","process":{"pid":4194305,"status":"running","stdio":{}}}}}`

// allowAll authenticates every caller as one and allows every call.
type allowAll struct{}

func (allowAll) Authenticate(*http.Request) (node.Caller, error) {
	return node.Caller{Name: "tester", Source: "oidc"}, nil
}

func (allowAll) Authorize(context.Context, node.Access) (bool, error) { return true, nil }

// The node agent wired as run wires it serves, after a node API pause and wake, a second pause
// and the VM's move to the node's disk, a shim API call and the runtime API calls they make,
// exactly the families workspace.md §The node agent's telemetry catalogues.
func TestTelemetry_TheServedFamiliesAreTheCatalogue(t *testing.T) {
	ctx := context.Background()
	registry := metrics.New()
	tel, err := newTelemetry(ctx, registry)
	require.NoError(t, err)
	t.Cleanup(func() { shutdownTelemetry(ctx, tel) })

	micad := &fakeRuntime{states: map[string]v1alpha2.MachineState{"m": v1alpha2.MachineState_MACHINE_STATE_RUNNING}}
	runtimeSrv := grpc.NewServer()
	v1alpha2.RegisterRuntimeServiceServer(runtimeSrv, micad)
	conn, err := runtimeapi.Dial(ctx, serveUnix(t, runtimeSrv), runtimeDialOptions(tel)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	state := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(state, []byte(heldRecords), 0o600))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	shim, err := node.NewShim(state, node.Runtimes{"mica-light": v1alpha2.NewRuntimeServiceClient(conn)}, log, time.Hour)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	require.NoError(t, shim.Instrument(tel.Meters.Meter(node.TelemetryScope)))

	shimSrv := grpc.NewServer(shimServerOptions(tel)...)
	v1alpha1.RegisterShimServiceServer(shimSrv, shim)
	shimConn, err := shimapi.Dial(ctx, serveUnix(t, shimSrv))
	require.NoError(t, err)
	t.Cleanup(func() { _ = shimConn.Close() })
	_, err = v1alpha1.NewShimServiceClient(shimConn).State(ctx, &v1alpha1.StateRequest{ContainerId: "vm"})
	require.NoError(t, err)

	api := httptest.NewServer(nodeAPIMiddleware(tel, ":7443")(node.NewNodeAPI(shim, allowAll{}, allowAll{}, nil, node.PortOptions{}, log)))
	t.Cleanup(api.Close)
	for _, call := range []string{"pause", "wake", "pause"} {
		resp, err := http.Post(api.URL+"/v1/namespaces/ns/sandboxes/workspace/"+call, "application/json", nil)
		require.NoError(t, err)
		var answer map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %v", call, answer)
	}

	addr := freeAddr(t)
	serveCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = metrics.Serve(serveCtx, addr, registry) }()

	sleeperCtx, stopSleeper := context.WithCancel(ctx)
	sleeperDone := make(chan struct{})
	go func() {
		defer close(sleeperDone)
		node.NewDiskSleeper(shim, node.DiskSleeperOptions{After: time.Nanosecond, Interval: 10 * time.Millisecond}, log).Run(sleeperCtx)
	}()
	// The Machine is gone before the move ends, and a sleeper stopped then has the move end with
	// the context's error, which is a failed move on SleepDuration and not the one asserted.
	require.Eventually(t, func() bool {
		body, ok := fetchMetrics(addr)
		return ok && strings.Contains(body, `mica_node_sleep_duration_seconds_count{mica_node_sleep_depth="NodeSnapshot",otel_scope`)
	}, 5*time.Second, 10*time.Millisecond, "the move of the paused VM to the node's disk is measured")
	require.True(t, micad.gone("m"))
	stopSleeper()
	<-sleeperDone

	got := scrape(t, addr)

	cat := catalogue(t)
	for _, name := range []string{node.SandboxCount, node.WakeDuration, node.PauseDuration, node.SleepDuration, node.DiskUsage, node.Reclaimed} {
		assert.Contains(t, cat, name)
	}
	var served, catalogued []string
	for family := range got {
		if owned(family) {
			served = append(served, family)
		}
	}
	for _, family := range cat {
		catalogued = append(catalogued, family)
	}
	slices.Sort(served)
	slices.Sort(catalogued)
	assert.Equal(t, catalogued, served)

	scope := `otel_scope_name="` + node.TelemetryScope + `",otel_scope_schema_url="",otel_scope_version=""`
	assert.Contains(t, got["mica_node_sandbox_count"], `mica_node_sandbox_count{mica_node_sandbox_state="Running",`+scope+`} 0`)
	assert.Contains(t, got["mica_node_sandbox_count"], `mica_node_sandbox_count{mica_node_sandbox_state="NodeSnapshot",`+scope+`} 1`)
	assert.Contains(t, got["mica_node_pause_duration_seconds"], `mica_node_pause_duration_seconds_count{`+scope+`} 2`)
	assert.Contains(t, got["mica_node_wake_duration_seconds"], `mica_node_wake_duration_seconds_count{mica_node_sleep_depth="Paused",`+scope+`} 1`)
	assert.Contains(t, got["mica_node_sleep_duration_seconds"], `mica_node_sleep_duration_seconds_count{mica_node_sleep_depth="NodeSnapshot",`+scope+`} 1`)
	assert.Contains(t, got["mica_node_disk_usage_bytes"], `mica_node_disk_usage_bytes{mica_node_disk_holder="Unowned",`+scope+`} 0`, "0 with no reclaimer")
	assert.Contains(t, got["mica_node_reclaimed_total"], `mica_node_reclaimed_total{mica_node_disk_holder="Machine",`+scope+`} 0`)
	has := func(family string, parts ...string) {
		t.Helper()
		assert.True(t, slices.ContainsFunc(got[family], func(l string) bool {
			for _, p := range parts {
				if !strings.Contains(l, p) {
					return false
				}
			}
			return true
		}), "%s has no sample with %v: %v", family, parts, got[family])
	}
	has("http_server_request_duration_seconds", "_count{", `http_route="/v1/namespaces/{namespace}/sandboxes/{name}/pause"`, `http_response_status_code="200"`)
	has("rpc_server_call_duration_seconds", "_count{", `rpc_method="mica.shim.v1alpha1.ShimService/State"`)
	has("rpc_client_call_duration_seconds", "_count{", `rpc_method="mica.runtime.v1alpha2.RuntimeService/PauseMachine"`)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

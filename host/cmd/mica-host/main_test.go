package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	ws     = "http://mica/v1alpha1/namespaces/team-a/sandboxes/ws-1"
	wanted = `{
  "apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
  "metadata": {"name": "ws-1", "namespace": "team-a"},
  "spec": {"podTemplate": {"spec": {
    "runtimeClassName": "mica-computer",
    "containers": [{"name": "ws", "image": "registry.test/ws@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}]
  }}}
}`
)

// micad is a runtime that has another program's Machine and makes none: each
// call that it does not know fails.
type micad struct {
	v1alpha2.UnimplementedRuntimeServiceServer

	mu      sync.Mutex
	renewal uint64
	length  *durationpb.Duration
}

func (m *micad) InspectDeadline(context.Context, *v1alpha2.InspectDeadlineRequest) (*v1alpha2.InspectDeadlineResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &v1alpha2.InspectDeadlineResponse{Status: &v1alpha2.DeadlineStatus{LastRenewalNumber: m.renewal}}, nil
}

func (m *micad) RenewDeadline(_ context.Context, r *v1alpha2.RenewDeadlineRequest) (*v1alpha2.RenewDeadlineResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renewal, m.length = r.GetRenewalNumber(), r.GetLength()
	return &v1alpha2.RenewDeadlineResponse{Status: &v1alpha2.DeadlineStatus{LastRenewalNumber: m.renewal}}, nil
}

func (m *micad) ListMachines(context.Context, *v1alpha2.ListMachinesRequest) (*v1alpha2.ListMachinesResponse, error) {
	return &v1alpha2.ListMachinesResponse{Machines: []*v1alpha2.Machine{{Id: "another-program-s"}}}, nil
}

func (m *micad) InspectMachine(context.Context, *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no such Machine")
}

func (m *micad) DeleteMachine(context.Context, *v1alpha2.DeleteMachineRequest) (*v1alpha2.DeleteMachineResponse, error) {
	return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no such Machine")
}

// lines is a log that the test reads while it is written.
type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

type host struct {
	t      *testing.T
	micad  *micad
	dir    string
	config string
	client *http.Client
}

func newHost(t *testing.T) *host {
	t.Helper()
	// The path of a Unix socket has 107 bytes at most.
	dir, err := os.MkdirTemp("", "host")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &host{t: t, micad: &micad{}, dir: dir, config: filepath.Join(dir, "host.json")}
	h.configure("mica-computer")
	h.client = clientOf(h.socket())
	return h
}

// clientOf answers a client whose every call goes to a Unix socket.
func clientOf(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

// configure writes the configuration, in which runtime names the micad.
func (h *host) configure(runtime string) {
	h.t.Helper()
	raw, err := json.Marshal(map[string]any{
		"socket":     map[string]string{"path": h.socket(), "mode": "0660"},
		"socket_dir": h.clients(),
		"state_dir":  filepath.Join(h.dir, "state"),
		"runtimes":   map[string]string{runtime: filepath.Join(h.dir, "micad.sock")},
	})
	require.NoError(h.t, err)
	require.NoError(h.t, os.WriteFile(h.config, raw, 0o600))
}

func (h *host) socket() string  { return filepath.Join(h.dir, "run", "host.sock") }
func (h *host) clients() string { return filepath.Join(h.dir, "run", "clients") }

func (h *host) serveMicad() {
	h.t.Helper()
	lis, err := net.Listen("unix", filepath.Join(h.dir, "micad.sock"))
	require.NoError(h.t, err)
	srv := grpc.NewServer()
	v1alpha2.RegisterRuntimeServiceServer(srv, h.micad)
	go func() { _ = srv.Serve(lis) }()
	h.t.Cleanup(srv.Stop)
}

// start runs mica-host until the function that it answers is called, or the
// test ends.
func (h *host) start() (log *lines, stop func()) {
	h.t.Helper()
	log = &lines{}
	ctx, cancel := context.WithCancel(h.t.Context())
	ended := make(chan error, 1)
	go func() { ended <- run(ctx, h.config, slog.New(slog.NewTextHandler(log, nil))) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-ended:
			assert.NoError(h.t, err)
		case <-time.After(30 * time.Second):
			assert.Fail(h.t, "mica-host did not stop")
		}
	})
	h.t.Cleanup(stop)
	return log, stop
}

// call answers the status and body of an answer, and zero while nothing
// answers.
func (h *host) call(method, body string) (int, []byte) {
	return h.callOf(h.client, method, ws, body)
}

func (h *host) callOf(client *http.Client, method, url, body string) (int, []byte) {
	req, err := http.NewRequestWithContext(h.t.Context(), method, url, strings.NewReader(body))
	require.NoError(h.t, err)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(h.t, err)
	return resp.StatusCode, got
}

// answers waits until a call answers code.
func (h *host) answers(code int, method, body string) *v1beta1.Sandbox {
	h.t.Helper()
	sandbox := &v1beta1.Sandbox{}
	require.Eventually(h.t, func() bool {
		status, got := h.call(method, body)
		return status == code && json.Unmarshal(got, sandbox) == nil
	}, 20*time.Second, 20*time.Millisecond, "%s never answered %d", method, code)
	return sandbox
}

func TestRun_KeepsASandboxFromItsPutToItsDelete(t *testing.T) {
	h := newHost(t)
	h.serveMicad()
	state := filepath.Join(h.dir, "state")
	require.NoError(t, os.Mkdir(state, 0o755))
	log, stop := h.start()

	made := h.answers(http.StatusCreated, http.MethodPut, wanted)
	info, err := os.Stat(h.socket())
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o660), info.Mode().Perm())
	info, err = os.Stat(state)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm(), "others read the Sandboxes")
	assert.Equal(t, fencingDeadline, h.micad.length.AsDuration())
	assert.Contains(t, log.String(), "machine=another-program-s")

	// The micad pulls no image, which the Sandbox says.
	require.Eventually(t, func() bool {
		conditions := h.answers(http.StatusOK, http.MethodGet, "").Status.Conditions
		return len(conditions) > 0 && conditions[0].Type == string(v1beta1.SandboxConditionReady) &&
			conditions[0].Status == "False" && conditions[0].Message != ""
	}, 20*time.Second, 20*time.Millisecond)

	stop()
	again, _ := h.start()
	assert.Equal(t, made.UID, h.answers(http.StatusOK, http.MethodGet, "").UID)
	assert.NotContains(t, again.String(), string(made.UID))

	status, _ := h.call(http.MethodDelete, "")
	assert.Less(t, status, 300)
	require.Eventually(t, func() bool {
		status, _ := h.call(http.MethodGet, "")
		return status == http.StatusNotFound
	}, 20*time.Second, 20*time.Millisecond, "the Sandbox was never deleted")
}

// A client socket opens the computer it names and no other, and is there again
// after a restart.
func TestRun_ServesTheComputersOfAClientSocket(t *testing.T) {
	h := newHost(t)
	h.serveMicad()
	_, stop := h.start()
	h.answers(http.StatusCreated, http.MethodPut, wanted)
	status, _ := h.callOf(h.client, http.MethodPut, "http://mica/v1alpha1/sockets/box", `{"computers": [{"namespace": "team-a", "name": "ws-1"}]}`)
	require.Equal(t, http.StatusCreated, status)
	client := clientOf(filepath.Join(h.clients(), "box", "computer.sock"))
	says := func(sandbox string, want int, problem string) {
		t.Helper()
		status, got := h.callOf(client, http.MethodGet, "http://mica/v1/namespaces/team-a/sandboxes/"+sandbox+"/"+computerapi.PathDescribe, "")
		assert.Equal(t, want, status, string(got))
		assert.Contains(t, string(got), problem)
	}
	// The micad makes no VM, so the computer that it may call has none.
	says("ws-1", http.StatusNotFound, "sandbox-not-found")
	says("ws-2", http.StatusForbidden, "forbidden")

	stop()
	h.start()
	h.answers(http.StatusOK, http.MethodGet, "")
	says("ws-1", http.StatusNotFound, "sandbox-not-found")
	says("ws-2", http.StatusForbidden, "forbidden")
}

func TestRun_LeavesTheHostToTheOneThatRuns(t *testing.T) {
	h := newHost(t)
	h.serveMicad()
	h.start()
	h.answers(http.StatusCreated, http.MethodPut, wanted)

	err := run(t.Context(), h.config, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "another program keeps its Sandboxes here")
	h.answers(http.StatusOK, http.MethodGet, "")
}

func TestRun_RefusesAConfigurationWithoutTheMicadOfAKeptSandbox(t *testing.T) {
	h := newHost(t)
	h.serveMicad()
	_, stop := h.start()
	h.answers(http.StatusCreated, http.MethodPut, wanted)
	stop()

	h.configure("mica-other")
	err := run(t.Context(), h.config, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, `no "mica-computer", which the Sandbox team-a/ws-1 names`)

	h.configure("mica-computer")
	h.start()
	h.answers(http.StatusOK, http.MethodGet, "")
}

func TestRun_StopsWhileItWaitsForAMicad(t *testing.T) {
	h := newHost(t)
	log, stop := h.start()
	require.Eventually(t, func() bool { return log.String() != "" }, 20*time.Second, 10*time.Millisecond)
	stop()
	_, err := os.Stat(h.socket())
	assert.ErrorIs(t, err, fs.ErrNotExist, "it served with no micad to run a computer")
}

func TestRun_RefusesAConfigurationItCannotRead(t *testing.T) {
	h := newHost(t)
	require.NoError(t, os.WriteFile(h.config, []byte(`{"runtime": {}}`), 0o600))
	err := run(t.Context(), h.config, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, `unknown field "runtime"`)
}

package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// bearerAuthn takes "Bearer <name>" as the caller <name>, for the test.
type bearerAuthn struct{}

func (bearerAuthn) Authenticate(r *http.Request) (Caller, error) {
	name, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return Caller{}, &AuthenticationError{Reason: "no credential"}
	}
	if name == "bad" {
		return Caller{}, &AuthenticationError{TokenGiven: true, Reason: "does not verify"}
	}
	return Caller{Name: name, Source: "oidc", Issuer: "test"}, nil
}

// tableAuthz allows what its table holds, and fails for the caller "broken".
type tableAuthz struct {
	allowed    map[string][]nodeapi.Action
	asked      []Resource
	properties []map[string]string
}

func (a *tableAuthz) Authorize(_ context.Context, access Access) (bool, error) {
	a.asked = append(a.asked, access.Resource)
	a.properties = append(a.properties, access.ActionProperties)
	if access.Caller.Name == "broken" {
		return false, errors.New("decision server timed out")
	}
	if slices.Contains(a.allowed[access.Caller.Name], access.Action) {
		return true, nil
	}
	return false, nil
}

// fakePods holds Pods by namespace/name, and fails a read while err is set.
type fakePods struct {
	pods  map[string]Pod
	err   error
	reads int
}

func (f *fakePods) Pod(_ context.Context, namespace, name string) (Pod, error) {
	f.reads++
	if f.err != nil {
		return Pod{}, f.err
	}
	p, ok := f.pods[namespace+"/"+name]
	if !ok {
		return Pod{}, ErrPodNotFound
	}
	return p, nil
}

// cleanPods holds the test Pod, which refers to no secret.
func cleanPods() *fakePods {
	return &fakePods{pods: map[string]Pod{"team-a/ws-1": {UID: "uid-1", Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ws", Env: []corev1.EnvVar{{Name: "A", Value: "b"}}}}}}}}
}

func newNodeAPI(t *testing.T) (*httptest.Server, *fakeRuntime, *tableAuthz) {
	t.Helper()
	srv, rt, authz, _ := newNodeAPIWith(t, cleanPods())
	return srv, rt, authz
}

func newNodeAPIWith(t *testing.T, pods PodReader) (*httptest.Server, *fakeRuntime, *tableAuthz, *Shim) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	authz := &tableAuthz{allowed: map[string][]nodeapi.Action{
		"alice": {nodeapi.ActionWake, nodeapi.ActionPause, nodeapi.ActionExec, nodeapi.ActionFileRead, nodeapi.ActionFileWrite, nodeapi.ActionTerminal},
		"bob":   {nodeapi.ActionWake, nodeapi.ActionFileRead},
	}}
	// HTTP/2 over TLS, as the node API is served: a terminal is full duplex.
	srv := httptest.NewUnstartedServer(NewNodeAPI(shim, bearerAuthn{}, authz, pods, PortOptions{}, slog.New(slog.DiscardHandler)))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, rt, authz, shim
}

func call(t *testing.T, srv *httptest.Server, caller, path, body string) *http.Response {
	t.Helper()
	return send(t, srv, http.MethodPost, caller, path, body)
}

func send(t *testing.T, srv *httptest.Server, method, caller, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	if caller != "" {
		req.Header.Set("Authorization", "Bearer "+caller)
	}
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func problemOf(t *testing.T, resp *http.Response) nodeapi.Problem {
	t.Helper()
	require.Equal(t, nodeapi.ProblemContentType, resp.Header.Get("Content-Type"))
	var p nodeapi.Problem
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&p))
	return p
}

const sandboxPath = "/v1/namespaces/team-a/sandboxes/ws-1"

func TestNodeAPIPauseAndWake(t *testing.T) {
	srv, rt, authz := newNodeAPI(t)
	resp := call(t, srv, "alice", sandboxPath+"/pause", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var state nodeapi.StateResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&state))
	assert.Equal(t, nodeapi.StatePaused, state.State)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("ctr-1"))
	assert.Equal(t, Resource{Sandbox: nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}, PodUID: "uid-1"}, authz.asked[0])

	resp = call(t, srv, "bob", sandboxPath+"/wake", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"))
}

func TestNodeAPIExecStreamsOutputAndExit(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","hi","there"]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.ExecContentType, resp.Header.Get("Content-Type"))
	var events []nodeapi.ExecEvent
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var e nodeapi.ExecEvent
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &e))
		events = append(events, e)
	}
	require.Len(t, events, 2)
	assert.Equal(t, nodeapi.StreamStdout, events[0].Stream)
	assert.Equal(t, "hi there\n", string(events[0].Data))
	require.NotNil(t, events[1].Exit)
	assert.Equal(t, int32(0), events[1].Exit.Code)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"), "an exec wakes the VM")
}

func TestNodeAPIProblems(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	for _, tc := range []struct {
		name, caller, path, body string
		want                     nodeapi.ProblemName
		header, value            string
	}{
		{"no credential", "", sandboxPath + "/wake", "", nodeapi.ProblemUnauthenticated, "WWW-Authenticate", `Bearer realm="mvm-node"`},
		{"bad token", "bad", sandboxPath + "/wake", "", nodeapi.ProblemUnauthenticated, "WWW-Authenticate", `Bearer realm="mvm-node", error="invalid_token"`},
		{"not allowed", "bob", sandboxPath + "/pause", "", nodeapi.ProblemForbidden, "", ""},
		{"no decision", "broken", sandboxPath + "/wake", "", nodeapi.ProblemAuthorizationUnavailable, "Retry-After", "1"},
		{"refused before not found", "bob", "/v1/namespaces/team-a/sandboxes/other/pause", "", nodeapi.ProblemForbidden, "", ""},
		{"not found when allowed", "alice", "/v1/namespaces/team-a/sandboxes/other/pause", "", nodeapi.ProblemSandboxNotFound, "", ""},
		{"bad namespace", "alice", "/v1/namespaces/Team/sandboxes/ws-1/wake", "", nodeapi.ProblemInvalidRequest, "", ""},
		{"exec without command", "alice", sandboxPath + "/exec", `{"command":[]}`, nodeapi.ProblemInvalidRequest, "", ""},
		{"exec with unknown field", "alice", sandboxPath + "/exec", `{"command":["ls"],"secret":"x"}`, nodeapi.ProblemInvalidRequest, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := call(t, srv, tc.caller, tc.path, tc.body)
			assert.Equal(t, tc.want.Status(), resp.StatusCode)
			if tc.header != "" {
				assert.Equal(t, tc.value, resp.Header.Get(tc.header))
			}
			p := problemOf(t, resp)
			assert.Equal(t, tc.want.TypeURI(), p.Type)
			assert.NotEmpty(t, p.Instance)
		})
	}
}

func TestNodeAPIStoppedVM(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","x"]}`)
	// The watch may have seen the stop already, which takes the VM off the
	// node; either way the call does not run.
	assert.Contains(t, []int{http.StatusConflict, http.StatusNotFound}, resp.StatusCode)
}

package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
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
	// "alice@bot-1" is the caller alice acted for by the actor bot-1.
	name, actor, _ := strings.Cut(name, "@")
	caller := Caller{Name: name, Source: "oidc", Issuer: "test"}
	if actor != "" {
		caller.Actor = Actor{Issuer: "actor-issuer", Subject: actor}
	}
	return caller, nil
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
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "ws", Env: []corev1.EnvVar{{Name: "A", Value: "b"}}}}}
	return &fakePods{pods: map[string]Pod{"team-a/ws-1": {UID: "uid-1", Spec: spec}, "team-a/ws-2": {UID: "uid-2", Spec: spec}}}
}

func newNodeAPI(t *testing.T) (*httptest.Server, *fakeRuntime, *tableAuthz) {
	t.Helper()
	srv, rt, authz, _ := newNodeAPIWith(t, cleanPods())
	return srv, rt, authz
}

func newNodeAPIWith(t *testing.T, pods PodReader) (*httptest.Server, *fakeRuntime, *tableAuthz, *Shim) {
	t.Helper()
	return newNodeAPILogged(t, pods, slog.New(slog.DiscardHandler))
}

func newNodeAPILogged(t *testing.T, pods PodReader, log *slog.Logger) (*httptest.Server, *fakeRuntime, *tableAuthz, *Shim) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	authz := &tableAuthz{allowed: map[string][]nodeapi.Action{
		"alice": {nodeapi.ActionWake, nodeapi.ActionPause, nodeapi.ActionExec, nodeapi.ActionFileRead, nodeapi.ActionFileWrite, nodeapi.ActionTerminal},
		"bob":   {nodeapi.ActionWake, nodeapi.ActionFileRead},
	}}
	// HTTP/2 over TLS, as the node API is served: a terminal is full duplex.
	srv := httptest.NewUnstartedServer(NewNodeAPI(shim, bearerAuthn{}, authz, pods, PortOptions{}, log))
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
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-1"))
	assert.Equal(t, Resource{Sandbox: nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}, PodUID: "uid-1"}, authz.asked[0])

	resp = call(t, srv, "bob", sandboxPath+"/wake", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"))
}

func TestNodeAPILogsEachAllowedCallWithItsCallerAndActor(t *testing.T) {
	var out syncBuffer
	srv, _, _, _ := newNodeAPILogged(t, cleanPods(), slog.New(slog.NewJSONHandler(&out, nil)))
	resp := call(t, srv, "alice@bot-1", sandboxPath+"/pause", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = call(t, srv, "bob", sandboxPath+"/pause", "")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = call(t, srv, "broken@bot-9", sandboxPath+"/pause", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	var allowed, forbidden, failed map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		switch rec["msg"] {
		case "node API call allowed":
			allowed = rec
		case "node API request forbidden":
			forbidden = rec
		case "node API authorization failed":
			failed = rec
		}
	}
	require.NotNil(t, allowed)
	assert.Equal(t, "alice", allowed["caller"])
	assert.Equal(t, "bot-1", allowed["actor"])
	assert.Equal(t, "actor-issuer", allowed["actor_issuer"])
	assert.Equal(t, string(nodeapi.ActionPause), allowed["action"])
	assert.NotEmpty(t, allowed["request_id"])
	assert.NotContains(t, allowed, "token")
	require.NotNil(t, forbidden)
	assert.Equal(t, "bob", forbidden["caller"])
	assert.Equal(t, "", forbidden["actor"])
	require.NotNil(t, failed)
	assert.Equal(t, "broken", failed["caller"])
	assert.Equal(t, "bot-9", failed["actor"])
	assert.Equal(t, "actor-issuer", failed["actor_issuer"])
}

func TestNodeAPIExecStreamsOutputAndExit(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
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
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "an exec wakes the VM")
}

// A command some of whose output was lost ends the stream with a line on stderr
// and an exit that is no success, and is killed, since nobody reads the rest.
func TestNodeAPIExecWhoseOutputWasLostFails(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	rt.set(func() {
		rt.onExecRead = func(string) error {
			return v1alpha2.NewOutputGone("the output before it was dropped", 9)
		}
	})
	resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["sleep","infinity"]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var events []nodeapi.ExecEvent
	for dec := json.NewDecoder(resp.Body); ; {
		var e nodeapi.ExecEvent
		if err := dec.Decode(&e); err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
		events = append(events, e)
	}
	require.Len(t, events, 2)
	assert.Equal(t, nodeapi.StreamStderr, events[0].Stream)
	assert.Equal(t, "mica: 9 bytes of the command's output are missing\n", string(events[0].Data))
	require.NotNil(t, events[1].Exit)
	assert.Equal(t, int32(exitCutShort), events[1].Exit.Code)
	assert.Contains(t, strings.Join(rt.callsMade(), "\n"), "SignalExec nodeapi-")
}

func TestNodeAPIProblems(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	for _, tc := range []struct {
		name, caller, path, body string
		want                     nodeapi.ProblemName
		header, value            string
	}{
		{"no credential", "", sandboxPath + "/wake", "", nodeapi.ProblemUnauthenticated, "WWW-Authenticate", `Bearer realm="mica-node"`},
		{"bad token", "bad", sandboxPath + "/wake", "", nodeapi.ProblemUnauthenticated, "WWW-Authenticate", `Bearer realm="mica-node", error="invalid_token"`},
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

// A Sandbox whose VM the node holds but which ended is not running, not
// absent; the control is a Sandbox the node holds nothing of, which is not
// found.
func TestNodeAPIStoppedVMIsNotRunningNotAbsent(t *testing.T) {
	srv, rt, _, shim := newNodeAPIWith(t, cleanPods())
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	require.Eventually(t, func() bool {
		target, _ := shim.vmOf(nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"})
		return target == nil
	}, 5*time.Second, 10*time.Millisecond, "the setup: the watch saw the VM stop")

	resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","x"]}`)
	assert.Equal(t, nodeapi.ProblemSandboxNotRunning.TypeURI(), problemOf(t, resp).Type)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)

	resp = call(t, srv, "alice", "/v1/namespaces/team-a/sandboxes/other/exec", `{"command":["echo","x"]}`)
	assert.Equal(t, nodeapi.ProblemSandboxNotFound.TypeURI(), problemOf(t, resp).Type)
}

// A command whose caller disconnects is killed in the VM, not left to run
// with nothing reading it; the control is one whose caller stays, which ends
// by itself and is not signalled.
func TestNodeAPIExecOfADisconnectedCallerIsKilled(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","stays"]}`)
	_, _ = io.Copy(io.Discard, resp.Body)
	assert.NotContains(t, strings.Join(rt.callsMade(), "\n"), "SignalExec", "the control: a command read to its end is not signalled")

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+sandboxPath+"/exec", strings.NewReader(`{"command":["sleep","infinity"]}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	go func() {
		if resp, err := srv.Client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	require.Eventually(t, func() bool {
		return strings.Contains(strings.Join(rt.callsMade(), "\n"), "Exec pod-1 sleep infinity")
	}, 5*time.Second, 10*time.Millisecond, "the setup: the command started")
	cancel()
	assert.Eventually(t, func() bool {
		return strings.Contains(strings.Join(rt.callsMade(), "\n"), "SignalExec nodeapi-")
	}, 5*time.Second, 10*time.Millisecond, "the command is killed once its caller is gone")
}

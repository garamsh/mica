package administration_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/onehost/administration"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/host/internal/onehost/clientsocket"
	"github.com/garamsh/mica/host/internal/onehost/signatures"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/lib/hostapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

const (
	ws     = "/v1alpha1/namespaces/team-a/sandboxes/ws-1"
	wanted = `{
  "apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
  "metadata": {"name": "ws-1", "namespace": "team-a", "labels": {"app": "ws"}},
  "spec": {"podTemplate": {"spec": {
    "runtimeClassName": "mica-computer",
    "containers": [{"name": "ws", "image": "registry.test/ws@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}]
  }}}
}`
)

// signatures answers as it is told, and counts.
type fakeSignatures struct {
	refusals []admission.Refusal
	err      error
	during   func()
	asked    int
}

func (s *fakeSignatures) Check(context.Context, *v1beta1.Sandbox) ([]admission.Refusal, error) {
	s.asked++
	if s.during != nil {
		s.during()
	}
	return s.refusals, s.err
}

type host struct {
	t          *testing.T
	dir        string
	store      *store.Store
	sockets    *clientsocket.Sockets
	signatures *fakeSignatures
	changes    int
	handler    http.Handler
}

func newHost(t *testing.T) *host {
	t.Helper()
	// The path of a Unix socket has 107 bytes at most.
	dir, err := os.MkdirTemp("", "host")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &host{t: t, dir: filepath.Join(dir, "sandboxes"), signatures: &fakeSignatures{}}
	held, err := store.Open(h.dir)
	require.NoError(t, err)
	t.Cleanup(held.Close)
	h.store = held
	h.sockets, err = clientsocket.Open(filepath.Join(dir, "sockets"), filepath.Join(dir, "clients"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, h.sockets.Serve(http.NotFoundHandler()))
	t.Cleanup(h.sockets.Close)
	h.handler = administration.New(administration.Options{
		Store: held, Sockets: h.sockets, Runtimes: []string{"mica-computer"}, Signatures: h.signatures,
		Changed: func() { h.changes++ }, Log: slog.New(slog.DiscardHandler),
	})
	return h
}

func (h *host) call(method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, httptest.NewRequestWithContext(h.t.Context(), method, path, strings.NewReader(body)))
	return w
}

// sandbox answers the Sandbox of an answer of code.
func (h *host) sandbox(w *httptest.ResponseRecorder, code int) *v1beta1.Sandbox {
	h.t.Helper()
	require.Equal(h.t, code, w.Code, w.Body.String())
	require.Equal(h.t, "application/json", w.Header().Get("Content-Type"))
	sandbox := &v1beta1.Sandbox{}
	require.NoError(h.t, json.Unmarshal(w.Body.Bytes(), sandbox))
	assert.Equal(h.t, "agents.x-k8s.io/v1beta1 Sandbox", sandbox.APIVersion+" "+sandbox.Kind)
	return sandbox
}

// problem answers the problem that an answer holds, by its name.
func (h *host) problem(w *httptest.ResponseRecorder, name hostapi.ProblemName) hostapi.Problem {
	h.t.Helper()
	var problem hostapi.Problem
	require.NoError(h.t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
	require.Equal(h.t, name, problem.Name(), w.Body.String())
	require.Equal(h.t, name.Status(), w.Code)
	return problem
}

func TestCalls_MakeChangeReadListAndDeleteASandbox(t *testing.T) {
	h := newHost(t)
	made := h.sandbox(h.call("PUT", ws, wanted), http.StatusCreated)
	assert.NotEmpty(t, made.UID)
	assert.Equal(t, 1, h.changes)
	assert.Equal(t, made, h.sandbox(h.call("GET", ws, ""), http.StatusOK))

	other := strings.ReplaceAll(strings.ReplaceAll(wanted, "team-a", "team-b"), "ws-1", "ws-2")
	h.sandbox(h.call("PUT", "/v1alpha1/namespaces/team-b/sandboxes/ws-2", other), http.StatusCreated)
	changed := h.sandbox(h.call("PUT", ws, strings.Replace(wanted, `"app": "ws"`, `"app": "new"`, 1)), http.StatusOK)
	assert.Equal(t, made.UID, changed.UID)
	assert.Equal(t, map[string]string{"app": "new"}, changed.Labels)
	assert.Equal(t, 2, h.signatures.asked, "an image is checked when its computer is made, and not again")

	for path, names := range map[string][]string{
		"/v1alpha1/sandboxes":                   {"ws-1", "ws-2"},
		"/v1alpha1/namespaces/team-b/sandboxes": {"ws-2"},
		"/v1alpha1/namespaces/team-c/sandboxes": {},
	} {
		w := h.call("GET", path, "")
		require.Equal(t, http.StatusOK, w.Code)
		var list struct{ Items []v1beta1.Sandbox }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		require.NotNil(t, list.Items, path)
		held := make([]string, len(list.Items))
		for i, sandbox := range list.Items {
			held[i] = sandbox.Name
		}
		assert.Equal(t, names, held, path)
	}

	before := h.changes
	assert.False(t, h.sandbox(h.call("DELETE", ws, ""), http.StatusAccepted).DeletionTimestamp.IsZero())
	assert.Equal(t, before+1, h.changes)
	h.problem(h.call("PUT", ws, wanted), hostapi.ProblemSandboxDeleting)
	require.NoError(t, h.store.Remove(nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}, made.UID))
	assert.Contains(t, h.problem(h.call("GET", ws, ""), hostapi.ProblemSandboxNotFound).Detail, "team-a/ws-1")
	h.problem(h.call("DELETE", ws, ""), hostapi.ProblemSandboxNotFound)
}

func TestPut_TakesTheNameOfItsPath(t *testing.T) {
	h := newHost(t)
	made := h.sandbox(h.call("PUT", ws, strings.Replace(wanted, `"name": "ws-1", "namespace": "team-a", `, "", 1)), http.StatusCreated)
	assert.Equal(t, "team-a/ws-1", made.Namespace+"/"+made.Name)
}

func TestPut_RefusesWhatItCannotTake(t *testing.T) {
	h := newHost(t)
	for name, tc := range map[string]struct {
		body    string
		problem hostapi.ProblemName
		detail  string
	}{
		"no JSON":           {`{`, hostapi.ProblemInvalidRequest, "not a Sandbox"},
		"an unknown field":  {strings.Replace(wanted, `"containers"`, `"contianers"`, 1), hostapi.ProblemInvalidRequest, `unknown field "spec.podTemplate.spec.contianers"`},
		"a field twice":     {strings.Replace(wanted, `"kind": "Sandbox"`, `"kind": "Pod", "kind": "Sandbox"`, 1), hostapi.ProblemInvalidRequest, `duplicate field "kind"`},
		"another name":      {strings.Replace(wanted, "ws-1", "ws-2", 1), hostapi.ProblemInvalidRequest, `metadata.name: the body has "ws-2" and the path "ws-1"`},
		"another namespace": {strings.Replace(wanted, "team-a", "team-b", 1), hostapi.ProblemInvalidRequest, `metadata.namespace: the body has "team-b"`},
		"too much":          {strings.Repeat(" ", hostapi.MaxBodyBytes+1), hostapi.ProblemBodyTooLarge, "1572864"},
		"an unknown uid":    {strings.Replace(wanted, `"name": "ws-1"`, `"name": "ws-1", "uid": "1"`, 1), hostapi.ProblemSandboxConflict, "metadata.uid"},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			assert.Contains(t, h.problem(h.call("PUT", ws, tc.body), tc.problem).Detail, tc.detail)
		})
	}
	assert.Zero(t, h.changes)
	assert.Empty(t, h.store.List(""))
	h.sandbox(h.call("PUT", ws, wanted+strings.Repeat(" ", hostapi.MaxBodyBytes-len(wanted))), http.StatusCreated)
}

func TestPut_NamesEachFieldThatIsRefused(t *testing.T) {
	h := newHost(t)
	refused := h.problem(h.call("PUT", ws, strings.Replace(wanted, `"containers"`, `"nodeName": "a", "hostPID": true, "containers"`, 1)), hostapi.ProblemSandboxRefused)
	fields := make([]string, len(refused.Refusals))
	for i, refusal := range refused.Refusals {
		fields[i] = refusal.Field
		assert.NotEmpty(t, refusal.Reason)
	}
	assert.ElementsMatch(t, []string{"spec.podTemplate.spec.nodeName", "spec.podTemplate.spec.hostPID"}, fields)
	assert.Zero(t, h.signatures.asked, "no registry is asked for what is refused anyway")
	assert.Empty(t, h.store.List(""))
}

func TestPut_MakesNothingOfAnImageThatIsNotTrusted(t *testing.T) {
	h := newHost(t)
	h.signatures.refusals = []admission.Refusal{{Field: "spec.podTemplate.spec.containers[0].image", Reason: "no signature"}}
	refused := h.problem(h.call("PUT", ws, wanted), hostapi.ProblemSandboxRefused)
	assert.Equal(t, []hostapi.Refusal{{Field: "spec.podTemplate.spec.containers[0].image", Reason: "no signature"}}, refused.Refusals)
	h.signatures.refusals, h.signatures.err = nil, errors.New("no route")
	w := h.call("PUT", ws, wanted)
	assert.Contains(t, h.problem(w, hostapi.ProblemSignaturesUnavailable).Detail, "no route")
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
	assert.Empty(t, h.store.List(""))
	assert.Zero(t, h.changes)
}

func TestPut_RefusesAnImageThatItsRegistryDoesNotHave(t *testing.T) {
	h := newHost(t)
	h.signatures.err = &signatures.MissingError{Missing: []admission.Refusal{{Field: "spec.podTemplate.spec.containers[0].image", Reason: "no such image"}}}
	refused := h.problem(h.call("PUT", ws, wanted), hostapi.ProblemSandboxRefused)
	assert.Equal(t, []hostapi.Refusal{{Field: "spec.podTemplate.spec.containers[0].image", Reason: "no such image"}}, refused.Refusals)
	assert.Empty(t, h.store.List(""))
}

// Another put may come while the signatures are read.
func TestPut_TakesTheComputerMadeWhileItsImagesWereChecked(t *testing.T) {
	h := newHost(t)
	var first *v1beta1.Sandbox
	h.signatures.during = func() {
		h.signatures.during = nil
		first = h.sandbox(h.call("PUT", ws, wanted), http.StatusCreated)
	}
	assert.Equal(t, first, h.sandbox(h.call("PUT", ws, wanted), http.StatusOK))
}

func TestCalls_SayWhatTheVersionLacksAndThatTheStateIsGone(t *testing.T) {
	h := newHost(t)
	for _, call := range []string{"GET /", "GET /v1/sandboxes", "POST " + ws, "DELETE /v1alpha1/sandboxes"} {
		method, path, _ := strings.Cut(call, " ")
		assert.Equal(t, call, h.problem(h.call(method, path, ""), hostapi.ProblemCallNotFound).Detail)
	}
	require.NoError(t, os.RemoveAll(h.dir))
	require.NoError(t, os.WriteFile(h.dir, nil, 0o600))
	h.problem(h.call("PUT", ws, wanted), hostapi.ProblemStateUnavailable)
	assert.Zero(t, h.changes)
}

func TestCalls_MakeChangeReadListAndDeleteAClientSocket(t *testing.T) {
	h := newHost(t)
	const box = "/v1alpha1/sockets/box"
	answered := func(w *httptest.ResponseRecorder, code int) hostapi.Socket {
		t.Helper()
		require.Equal(t, code, w.Code, w.Body.String())
		var socket hostapi.Socket
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &socket))
		return socket
	}
	made := answered(h.call("PUT", box, `{"computers": [{"namespace": "team-a", "name": "ws-1"}], "roles": ["agent"]}`), http.StatusCreated)
	assert.Equal(t, hostapi.Socket{
		Name: "box", Computers: []hostapi.Computer{{Namespace: "team-a", Name: "ws-1"}}, Roles: []string{"agent"}, Path: made.Path,
	}, made)
	info, err := os.Stat(made.Path)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSocket, info.Mode().Type())
	changed := answered(h.call("PUT", box, `{"name": "box", "computers": [{"namespace": "team-a", "name": "ws-2"}]}`), http.StatusOK)
	assert.Equal(t, "ws-2", changed.Computers[0].Name)
	assert.Equal(t, changed, answered(h.call("GET", box, ""), http.StatusOK))
	var list struct{ Items []hostapi.Socket }
	require.NoError(t, json.Unmarshal(h.call("GET", "/v1alpha1/sockets", "").Body.Bytes(), &list))
	assert.Equal(t, []hostapi.Socket{changed}, list.Items)

	w := h.call("DELETE", box, "")
	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
	assert.Equal(t, "box", h.problem(h.call("GET", box, ""), hostapi.ProblemSocketNotFound).Detail)
	h.problem(h.call("DELETE", box, ""), hostapi.ProblemSocketNotFound)
	assert.JSONEq(t, `{"items": []}`, h.call("GET", "/v1alpha1/sockets", "").Body.String())
	assert.Zero(t, h.changes, "a socket is no Sandbox")
}

func TestPutSocket_RefusesWhatItCannotTake(t *testing.T) {
	h := newHost(t)
	for name, tc := range map[string]struct {
		body    string
		problem hostapi.ProblemName
		detail  string
	}{
		"no JSON":          {`{`, hostapi.ProblemInvalidRequest, "not a client socket"},
		"an unknown field": {`{"computer": {}}`, hostapi.ProblemInvalidRequest, `unknown field "computer"`},
		"another name":     {`{"name": "other"}`, hostapi.ProblemInvalidRequest, `name: the body has "other" and the path "box"`},
		"no computer":      {`{}`, hostapi.ProblemInvalidRequest, "computers: the socket opens none"},
		"a negative user":  {`{"user": -1}`, hostapi.ProblemInvalidRequest, "user"},
		"too much":         {strings.Repeat(" ", hostapi.MaxBodyBytes+1), hostapi.ProblemBodyTooLarge, "1572864"},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			assert.Contains(t, h.problem(h.call("PUT", "/v1alpha1/sockets/box", tc.body), tc.problem).Detail, tc.detail)
		})
	}
	assert.Empty(t, h.sockets.List())
}

func TestNew_ServesEveryCallOfTheContract(t *testing.T) {
	h := newHost(t)
	for _, call := range hostapi.Calls() {
		path := strings.NewReplacer("{namespace}", "team-a", "{name}", "ws-1").Replace(call.Pattern)
		w := h.call(call.Method, path, wanted)
		var problem hostapi.Problem
		_ = json.Unmarshal(w.Body.Bytes(), &problem)
		assert.NotEqual(t, hostapi.ProblemCallNotFound, problem.Name(), "%s %s", call.Method, call.Pattern)
	}
}

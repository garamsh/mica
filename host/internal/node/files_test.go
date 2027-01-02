package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func TestNodeAPIFileWriteThenRead(t *testing.T) {
	srv, rt, authz := newNodeAPI(t)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	content := strings.Repeat("x", fileChunkBytes+10)
	resp := send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/a.txt&owner=1000:100", content)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "a file call wakes the VM")
	assert.Equal(t, map[string]string{nodeapi.PropertyPath: "/work/a.txt"}, authz.properties[len(authz.properties)-1], "the path is the action's property")

	resp = send(t, srv, http.MethodGet, "bob", sandboxPath+"/file?path=/work/a.txt", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.FileContentType, resp.Header.Get("Content-Type"))
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
}

// A file that changed while it was read is file-changed while the answer has not
// begun, and ends an answer that has begun short, so no client takes it for
// whole. The control is another failure of the read before the answer.
func TestNodeAPIFileReadOfAChangingFile(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/a.txt", strings.Repeat("x", fileChunkBytes)).StatusCode)
	read := func(end error, after int) *http.Response {
		rt.set(func() { rt.readEnd, rt.readBytes = end, after })
		return send(t, srv, http.MethodGet, "alice", sandboxPath+"/file?path=/work/a.txt", "")
	}
	changed := v1alpha2.NewFileChanged("/work/a.txt changed while it was read")

	resp := read(changed, 0)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemFileChanged.TypeURI(), problemOf(t, resp).Type)
	resp = read(v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "the disk failed"), 0)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemRuntimeFailed.TypeURI(), problemOf(t, resp).Type)

	resp = read(changed, fileChunkBytes-1)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err := io.ReadAll(resp.Body)
	require.Error(t, err, "the answer has no end")
}

func TestNodeAPIFileWriteCutShortKeepsTheFile(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/a.txt", "whole").StatusCode)

	// An HTTP/1.1 body that ends 93 bytes short of its Content-Length: its
	// reader answers io.ErrUnexpectedEOF, as net/http's does for a cut-off
	// upload. The request's context stays live, so nothing else stops the
	// write.
	raw := "PUT " + sandboxPath + "/file?path=/work/a.txt HTTP/1.1\r\nHost: node\r\nAuthorization: Bearer alice\r\nContent-Length: 100\r\n\r\npartial"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	require.NoError(t, err)
	req = req.WithContext(t.Context())
	rec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, req)
	resp := rec.Result()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemInvalidRequest.TypeURI(), problemOf(t, resp).Type)

	resp = send(t, srv, http.MethodGet, "alice", sandboxPath+"/file?path=/work/a.txt", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "whole", string(got), "a cut-off body leaves the old content")
}

func TestNodeAPIFileListSearchAndPatch(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	for _, p := range []string{"/work/a.go", "/work/b.txt"} {
		require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path="+p, "data").StatusCode)
	}

	resp := send(t, srv, http.MethodGet, "alice", sandboxPath+"/files?path=/work", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list nodeapi.FileListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	assert.Equal(t, []nodeapi.FileEntry{{Path: "/work/a.go", Kind: nodeapi.EntryFile, Size: 4}, {Path: "/work/b.txt", Kind: nodeapi.EntryFile, Size: 4}}, list.Entries)

	resp = send(t, srv, http.MethodGet, "alice", sandboxPath+"/files/search?path=/work&pattern=*.go", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var found nodeapi.FileSearchResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&found))
	assert.Equal(t, []string{"a.go"}, found.Matches)

	digest := "sha256:" + strings.Repeat("0", 64)
	body := `{"baseDigest":"` + digest + `","expectedDigest":"` + digest + `","patch":"cGF0Y2g=","owner":{"uid":1,"gid":2}}`
	resp = send(t, srv, http.MethodPatch, "alice", sandboxPath+"/file?path=/work/a.go", body)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Len(t, rt.patches, 1)
	assert.Equal(t, "/work/a.go", rt.patches[0].GetPath())
	assert.Equal(t, []byte("patch"), rt.patches[0].GetPatch())
	assert.Equal(t, uint32(2), rt.patches[0].GetOwner().GetGid())
}

func TestNodeAPIFileRemove(t *testing.T) {
	srv, rt, authz := newNodeAPI(t)
	for _, p := range []string{"/work/a.txt", "/work/sub/b.txt"} {
		require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path="+p, "data").StatusCode)
	}
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)

	resp := send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "a removal wakes the VM")
	assert.Equal(t, map[string]string{nodeapi.PropertyPath: "/work/a.txt"}, authz.properties[len(authz.properties)-1], "the path is the action's property")
	assert.Equal(t, http.StatusNotFound, send(t, srv, http.MethodGet, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode, "the file is gone")
	assert.Equal(t, http.StatusNoContent, send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode, "a repeat succeeds")

	resp = send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/sub", "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	p := problemOf(t, resp)
	assert.Equal(t, nodeapi.ProblemFileNotRemovable.TypeURI(), p.Type)
	assert.Contains(t, p.Detail, "not empty", "the detail carries micad's reason")
	assert.Equal(t, http.StatusOK, send(t, srv, http.MethodGet, "alice", sandboxPath+"/file?path=/work/sub/b.txt", "").StatusCode, "a refused removal removes nothing")
	assert.Equal(t, []string{"/work/a.txt", "/work/a.txt", "/work/sub"}, rt.removes)
}

// A handler whose micad serves a release before Remove file is not sent it,
// and the VM is not woken for it.
func TestNodeAPIFileRemoveNeedsTheReleaseThatAddedIt(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/a.txt", "data").StatusCode)
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	rt.mu.Lock()
	rt.release = removeFileRelease - 1
	rt.mu.Unlock()

	resp := send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "")
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	p := problemOf(t, resp)
	assert.Equal(t, nodeapi.ProblemRuntimeFailed.TypeURI(), p.Type)
	assert.Contains(t, p.Detail, "release 3")
	assert.Empty(t, rt.removes, "micad is not asked")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, rt.state("pod-1"), "the VM is not woken")

	// Control: the release that added it removes.
	rt.mu.Lock()
	rt.release = removeFileRelease
	rt.mu.Unlock()
	assert.Equal(t, http.StatusNoContent, send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode)
	assert.Equal(t, []string{"/work/a.txt"}, rt.removes)
}

func TestNodeAPIFileProblems(t *testing.T) {
	srv, _, _ := newNodeAPI(t)
	for _, tc := range []struct {
		name, method, caller, path, body string
		want                             nodeapi.ProblemName
	}{
		{"missing file", http.MethodGet, "alice", sandboxPath + "/file?path=/nope", "", nodeapi.ProblemFileNotFound},
		{"no path", http.MethodGet, "alice", sandboxPath + "/file", "", nodeapi.ProblemInvalidRequest},
		{"relative path", http.MethodGet, "alice", sandboxPath + "/files?path=work", "", nodeapi.ProblemInvalidRequest},
		{"unclean path", http.MethodPut, "alice", sandboxPath + "/file?path=/work/../etc/x", "x", nodeapi.ProblemInvalidRequest},
		{"root as file", http.MethodPut, "alice", sandboxPath + "/file?path=/", "x", nodeapi.ProblemInvalidRequest},
		{"bad owner", http.MethodPut, "alice", sandboxPath + "/file?path=/a&owner=root", "x", nodeapi.ProblemInvalidRequest},
		{"write is not read", http.MethodPut, "bob", sandboxPath + "/file?path=/a", "x", nodeapi.ProblemForbidden},
		{"search without pattern", http.MethodGet, "alice", sandboxPath + "/files/search?path=/work", "", nodeapi.ProblemInvalidRequest},
		{"remove is not read", http.MethodDelete, "bob", sandboxPath + "/file?path=/a", "", nodeapi.ProblemForbidden},
		{"remove the root", http.MethodDelete, "alice", sandboxPath + "/file?path=/", "", nodeapi.ProblemInvalidRequest},
		{"patch with bad digest", http.MethodPatch, "alice", sandboxPath + "/file?path=/a", `{"baseDigest":"x","expectedDigest":"y","patch":"cA=="}`, nodeapi.ProblemInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := send(t, srv, tc.method, tc.caller, tc.path, tc.body)
			assert.Equal(t, tc.want.Status(), resp.StatusCode)
			assert.Equal(t, tc.want.TypeURI(), problemOf(t, resp).Type)
		})
	}
}

func TestNodeAPIRefusesAGuestCallWhileThePodRefersToASecret(t *testing.T) {
	pods := cleanPods()
	secretPod := pods.pods["team-a/ws-1"]
	secretPod.Spec.Containers[0].Env = append(secretPod.Spec.Containers[0].Env, corev1.EnvVar{
		Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}, Key: "k"}},
	})
	pods.pods["team-a/ws-1"] = secretPod
	srv, _, _, _ := newNodeAPIWith(t, pods)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, sandboxPath + "/exec", `{"command":["echo","x"]}`},
		{http.MethodGet, sandboxPath + "/file?path=/etc/hosts", ""},
		{http.MethodPut, sandboxPath + "/file?path=/a", "x"},
		{http.MethodDelete, sandboxPath + "/file?path=/a", ""},
		{http.MethodPost, sandboxPath + "/terminal", `{"command":["sh"],"size":{"rows":24,"columns":80}}`},
	} {
		resp := send(t, srv, c.method, "alice", c.path, c.body)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, c.path)
		p := problemOf(t, resp)
		assert.Equal(t, nodeapi.ProblemSecretReference.TypeURI(), p.Type)
		assert.Contains(t, p.Detail, "spec.containers[0].env[1]")
		assert.NotContains(t, p.Detail, `"s"`, "the detail names no secret")
	}
	assert.Equal(t, 1, pods.reads, "a Pod is read once, by uid")

	// Control: wake runs nothing in the guest and is not checked.
	assert.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
}

func TestNodeAPIRefusesAGuestCallWhenThePodCannotBeRead(t *testing.T) {
	for name, pods := range map[string]PodReader{
		"no API server":    nil,
		"API server fails": &fakePods{err: errors.New("connection refused")},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, _, _ := newNodeAPIWith(t, pods)
			resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","x"]}`)
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, "1", resp.Header.Get("Retry-After"))
			assert.Equal(t, nodeapi.ProblemPodPolicyUnavailable.TypeURI(), problemOf(t, resp).Type)
		})
	}
	t.Run("another Pod of the same name", func(t *testing.T) {
		pods := cleanPods()
		p := pods.pods["team-a/ws-1"]
		p.UID = "uid-2"
		pods.pods["team-a/ws-1"] = p
		srv, _, _, _ := newNodeAPIWith(t, pods)
		resp := call(t, srv, "alice", sandboxPath+"/exec", `{"command":["echo","x"]}`)
		assert.Equal(t, nodeapi.ProblemSandboxNotFound.TypeURI(), problemOf(t, resp).Type)
	})
}

// A removal micad refuses because the VM stopped after it was woken is
// sandbox-not-running, not file-not-removable. The control is a directory
// that is not empty, which the running VM refuses as file-not-removable.
func TestNodeAPIFileRemoveOfAStoppedVMIsNotRunning(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/sub/b.txt", "data").StatusCode)

	resp := send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/sub", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemFileNotRemovable.TypeURI(), problemOf(t, resp).Type, "the control: a running VM's refusal is the file's")

	rt.set(func() {
		rt.onRemove = func(string) { rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED) }
	})
	resp = send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/sub/b.txt", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemSandboxNotRunning.TypeURI(), problemOf(t, resp).Type)
}

// A patch whose file is at neither digest is file-conflict, and a patch micad
// refuses because the VM stopped after it was woken is sandbox-not-running.
func TestNodeAPIFilePatchBodyLimit(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	digest := "sha256:" + strings.Repeat("0", 64)
	body := `{"baseDigest":"` + digest + `","expectedDigest":"` + digest + `","patch":"cGF0Y2g="}`
	path := sandboxPath + "/file?path=/work/a.go"
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", path, "data").StatusCode)
	padded := func(n int) string { return body[:len(body)-1] + strings.Repeat(" ", n-len(body)) + "}" }

	resp := send(t, srv, http.MethodPatch, "alice", path, padded(nodeapi.MaxPatchBytes))
	require.Equal(t, http.StatusNoContent, resp.StatusCode, "control: a body at the limit is taken")

	resp = send(t, srv, http.MethodPatch, "alice", path, padded(nodeapi.MaxPatchBytes+1))
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemFileTooLarge.TypeURI(), problemOf(t, resp).Type)

	// A body of no stated length is counted as it is read.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, srv.URL+path, io.MultiReader(strings.NewReader(padded(nodeapi.MaxPatchBytes+1))))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	resp, err = srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemFileTooLarge.TypeURI(), problemOf(t, resp).Type)
	assert.Len(t, rt.patches, 1, "only the body at the limit reached the runtime")
}

func TestNodeAPIFilePatchConflict(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodPut, "alice", sandboxPath+"/file?path=/work/a.go", "data").StatusCode)
	digest := "sha256:" + strings.Repeat("a", 64)
	body := `{"baseDigest":"` + digest + `","expectedDigest":"` + digest + `","patch":"cGF0Y2g="}`
	rt.set(func() {
		rt.patchErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the file is at neither the base nor the expected digest")
	})

	resp := send(t, srv, http.MethodPatch, "alice", sandboxPath+"/file?path=/work/a.go", body)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemFileConflict.TypeURI(), problemOf(t, resp).Type)

	rt.set(func() { rt.onPatch = func() { rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_STOPPED) } })
	resp = send(t, srv, http.MethodPatch, "alice", sandboxPath+"/file?path=/work/a.go", body)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemSandboxNotRunning.TypeURI(), problemOf(t, resp).Type)
}

// A removal reads the handler's release once, not at every call, and reads
// it again once micad answers the call unsupported, as a micad rolled back
// does.
func TestNodeAPIFileRemoveReadsTheReleaseOnce(t *testing.T) {
	srv, rt, _ := newNodeAPI(t)
	infoCalls := func() int {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.infoCalls
	}
	before := infoCalls()
	for range 3 {
		require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode)
	}
	assert.Equal(t, before+1, infoCalls(), "three removals read the release once")

	rt.mu.Lock()
	rt.removeUnsupported = true
	rt.mu.Unlock()
	assert.NotEqual(t, http.StatusNoContent, send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode)
	rt.mu.Lock()
	rt.removeUnsupported = false
	rt.mu.Unlock()
	require.Equal(t, http.StatusNoContent, send(t, srv, http.MethodDelete, "alice", sandboxPath+"/file?path=/work/a.txt", "").StatusCode)
	assert.Equal(t, before+2, infoCalls(), "an unsupported answer has the release read again")
}

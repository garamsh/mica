package computertest

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/internal/baseapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/internal/script"
)

func baseScenarios() []Scenario {
	return []Scenario{
		{Name: "Exec", Part: PartBase, run: checkExec},
		{Name: "ExecRefusals", Part: PartBase, run: checkExecRefusals},
		{Name: "Terminal", Part: PartBase, run: checkTerminal},
		{Name: "Files", Part: PartBase, run: checkFiles},
		{Name: "FilePatch", Part: PartBase, run: checkFilePatch},
		{Name: "Ports", Part: PartBase, run: checkPorts},
		{Name: "SleepAndWake", Part: PartBase, run: checkSleepAndWake},
		{Name: "Refusal", Part: PartBase, run: checkBaseRefusal},
		{Name: "Credentials", Part: PartBase, Policy: true, run: checkBaseCredentials},
	}
}

// problem makes a call that has to be refused with the status and the problem's name.
func (s *suite) problem(cred Credential, method, path, body string, status int, name string) http.Header {
	s.Helper()
	got, header, data := s.request(cred, method, path, []byte(body))
	require.Equal(s, status, got, "%s %s: %s", method, path, data)
	require.Equal(s, "application/problem+json", header.Get("Content-Type"))
	var p struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
	}
	require.NoError(s, json.Unmarshal(data, &p))
	assert.True(s, strings.HasSuffix(p.Type, "/"+name), "the problem %s is not %s", p.Type, name)
	assert.Equal(s, status, p.Status)
	assert.NotEmpty(s, p.Title)
	return header
}

func (s *suite) marshal(v any) string {
	data, err := json.Marshal(v)
	require.NoError(s, err)
	return string(data)
}

// lines reads the lines of an exec or terminal until its exit: what it printed on each stream, and
// how it ended, nil when the answer ended without it.
func (s *suite) lines(body io.Reader) (map[string]string, *baseapi.Exit) {
	s.Helper()
	printed := map[string]string{}
	lines := bufio.NewScanner(body)
	for lines.Scan() {
		var e baseapi.Event
		require.NoError(s, json.Unmarshal(lines.Bytes(), &e))
		printed[e.Stream] += string(e.Data)
		if e.Exit != nil {
			return printed, e.Exit
		}
	}
	require.NotErrorIs(s, lines.Err(), context.DeadlineExceeded, "the command did not end")
	return printed, nil
}

func (s *suite) exec(cred Credential, command []string) (map[string]string, *baseapi.Exit) {
	s.Helper()
	resp := s.do(cred, http.MethodPost, "exec", strings.NewReader(s.marshal(baseapi.Exec{Command: command})))
	require.Equal(s, http.StatusOK, resp.StatusCode)
	require.Equal(s, baseapi.StreamContentType, resp.Header.Get("Content-Type"))
	return s.lines(resp.Body)
}

func checkExec(s *suite) {
	printed, exit := s.exec(s.Agent, script.Echo("hello"))
	assert.Equal(s, map[string]string{"stdout": "hello\n", "": ""}, printed)
	assert.Equal(s, &baseapi.Exit{}, exit)

	printed, exit = s.exec(s.Agent, script.Shell(script.Err))
	assert.Equal(s, "oops\n", printed["stderr"])
	assert.Equal(s, &baseapi.Exit{}, exit)

	_, exit = s.exec(s.Agent, script.Shell(script.Fail))
	assert.Equal(s, &baseapi.Exit{Code: 3}, exit)
}

func checkExecRefusals(s *suite) {
	for _, body := range []string{`{}`, `{"command":[]}`, `{"command":["echo"],"unknown":1}`, `no JSON`} {
		s.problem(s.Agent, http.MethodPost, "exec", body, http.StatusBadRequest, "invalid-request")
	}
}

func checkTerminal(s *suite) {
	body, input := io.Pipe()
	s.Cleanup(func() { _ = input.Close() })
	line := func(v any) {
		_, err := io.WriteString(input, s.marshal(v)+"\n")
		assert.NoError(s, err)
	}
	go func() {
		line(baseapi.TerminalStart{Command: script.Copy(), Size: baseapi.Size{Rows: 24, Columns: 80}})
	}()
	// The answer begins before the input ends.
	resp := s.do(s.Agent, http.MethodPost, "terminal", body)
	require.Equal(s, http.StatusOK, resp.StatusCode)
	go func() {
		line(baseapi.TerminalInput{Data: []byte("hello\n")})
		line(baseapi.TerminalInput{Resize: &baseapi.Size{Rows: 50, Columns: 120}})
		line(baseapi.TerminalInput{Data: []byte{4}})
	}()
	printed, exit := s.lines(resp.Body)
	assert.Contains(s, printed[""], "hello")
	assert.Equal(s, &baseapi.Exit{}, exit)

	for _, body := range []string{"", "{}\n", `{"command":["cat"],"size":{"rows":0,"columns":80}}` + "\n"} {
		s.problem(s.Agent, http.MethodPost, "terminal", body, http.StatusBadRequest, "invalid-request")
	}
}

func fileURL(call, path string) string { return call + "?path=" + url.QueryEscape(path) }

func (s *suite) noContent(method, path, body string) {
	s.Helper()
	status, _, data := s.request(s.Agent, method, path, []byte(body))
	require.Equal(s, http.StatusNoContent, status, "%s %s: %s", method, path, data)
}

func (s *suite) read(path string) string {
	s.Helper()
	status, header, data := s.request(s.Agent, http.MethodGet, fileURL("file", path), nil)
	require.Equal(s, http.StatusOK, status, "%s", data)
	assert.Equal(s, "application/octet-stream", header.Get("Content-Type"))
	return string(data)
}

func checkFiles(s *suite) {
	dir := s.dir() + "/computertest"
	one, two := dir+"/one.txt", dir+"/sub/two.txt"
	s.noContent(http.MethodPut, fileURL("file", one), "one\n")
	s.noContent(http.MethodPut, fileURL("file", two), "two")
	assert.Equal(s, "one\n", s.read(one))
	s.noContent(http.MethodPut, fileURL("file", one), "")
	assert.Empty(s, s.read(one), "a write replaces the whole file")

	status, _, data := s.request(s.Agent, http.MethodGet, fileURL("files", dir), nil)
	require.Equal(s, http.StatusOK, status, "%s", data)
	var list struct {
		Entries []baseapi.Entry `json:"entries"`
	}
	require.NoError(s, json.Unmarshal(data, &list))
	kinds := map[string]string{}
	for _, e := range list.Entries {
		kinds[e.Path] = e.Kind
	}
	assert.Equal(s, map[string]string{one: "file", dir + "/sub": "directory"}, kinds)

	status, _, data = s.request(s.Agent, http.MethodGet, fileURL("files/search", dir)+"&pattern="+url.QueryEscape("**/*.txt"), nil)
	require.Equal(s, http.StatusOK, status, "%s", data)
	var found struct {
		Matches []string `json:"matches"`
	}
	require.NoError(s, json.Unmarshal(data, &found))
	assert.ElementsMatch(s, []string{one, two}, found.Matches)

	s.problem(s.Agent, http.MethodDelete, fileURL("file", dir), "", http.StatusConflict, "file-not-removable")
	for _, path := range []string{two, dir + "/sub", one, dir} {
		s.noContent(http.MethodDelete, fileURL("file", path), "")
	}
	s.noContent(http.MethodDelete, fileURL("file", one), "")
	s.problem(s.Agent, http.MethodGet, fileURL("file", one), "", http.StatusNotFound, "file-not-found")
	for _, path := range []string{"", "relative", "/a/../b", "/"} {
		s.problem(s.Agent, http.MethodGet, fileURL("file", path), "", http.StatusBadRequest, "invalid-request")
	}
}

func checkFilePatch(s *suite) {
	digest := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	path := fileURL("file", s.dir()+"/computertest-patch.txt")
	before, after := "one\ntwo\nthree\n", "one\n2\nthree\n"
	s.noContent(http.MethodPut, path, before)
	patch := baseapi.Patch{BaseDigest: digest(before), ExpectedDigest: digest(after), Patch: []byte("--- a\n+++ b\n@@ -1,3 +1,3 @@\n one\n-two\n+2\n three\n")}
	s.noContent(http.MethodPatch, path, s.marshal(patch))
	assert.Equal(s, after, s.read(s.dir()+"/computertest-patch.txt"))
	s.noContent(http.MethodPatch, path, s.marshal(patch))
	assert.Equal(s, after, s.read(s.dir()+"/computertest-patch.txt"), "a patch that was applied is not applied again")

	s.noContent(http.MethodPut, path, "other\n")
	s.problem(s.Agent, http.MethodPatch, path, s.marshal(patch), http.StatusConflict, "file-conflict")
	assert.Equal(s, "other\n", s.read(s.dir()+"/computertest-patch.txt"))
	s.noContent(http.MethodDelete, path, "")
}

// testPort is a port nothing in the computer listens on.
const testPort = "47113"

func checkPorts(s *suite) {
	ports := func() []int {
		status, _, data := s.request(s.Agent, http.MethodGet, "ports", nil)
		require.Equal(s, http.StatusOK, status, "%s", data)
		var list struct {
			Ports []baseapi.Port `json:"ports"`
		}
		require.NoError(s, json.Unmarshal(data, &list))
		numbers := []int{}
		for _, p := range list.Ports {
			numbers = append(numbers, p.Port)
		}
		return numbers
	}
	require.NotContains(s, ports(), 47113)
	s.problem(s.Agent, http.MethodGet, "ports/"+testPort+"/proxy/", "", http.StatusNotFound, "port-not-exposed")
	for range 2 {
		status, _, data := s.request(s.Agent, http.MethodPut, "ports/"+testPort, nil)
		require.Equal(s, http.StatusOK, status, "%s", data)
	}
	assert.Contains(s, ports(), 47113)
	s.problem(s.Agent, http.MethodGet, "ports/"+testPort+"/proxy/", "", http.StatusBadGateway, "port-unreachable")
	for range 2 {
		s.noContent(http.MethodDelete, "ports/"+testPort, "")
	}
	assert.NotContains(s, ports(), 47113)
	s.problem(s.Agent, http.MethodPut, "ports/0", "", http.StatusBadRequest, "invalid-request")
}

// power makes a wake or a pause, which answers the same when it is made again.
func (s *suite) power(call, state string) {
	s.Helper()
	for range 2 {
		status, _, data := s.request(s.Agent, http.MethodPost, call, nil)
		require.Equal(s, http.StatusOK, status, "%s", data)
		require.JSONEq(s, `{"state":"`+state+`"}`, string(data))
	}
}

func checkSleepAndWake(s *suite) {
	s.power("pause", "Paused")
	s.power("wake", "Running")
	s.power("pause", "Paused")
	// A call that runs in the computer wakes it.
	printed, _ := s.exec(s.Agent, script.Echo("awake"))
	assert.Equal(s, "awake\n", printed["stdout"])
}

func checkBaseRefusal(s *suite) {
	s.need(s.Outsider != (Credential{}), "Outsider")
	s.problem(s.Outsider, http.MethodPost, "wake", "", http.StatusForbidden, "forbidden")
}

func checkBaseCredentials(s *suite) {
	header := s.problem(Credential{Token: "not-a-token"}, http.MethodPost, "wake", "", http.StatusUnauthorized, "unauthenticated")
	assert.Contains(s, header.Get("WWW-Authenticate"), "Bearer")
	s.need(s.PolicyDown != nil, "PolicyDown")
	defer s.PolicyDown()()
	header = s.problem(s.Agent, http.MethodPost, "wake", "", http.StatusServiceUnavailable, "authorization-unavailable")
	assert.NotEmpty(s, header.Get("Retry-After"))
}

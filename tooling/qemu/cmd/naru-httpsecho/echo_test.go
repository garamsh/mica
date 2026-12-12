package main

import (
	"bytes"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a log the server's handler and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func serve(t *testing.T) (*httptest.Server, *syncBuffer) {
	t.Helper()
	log := &syncBuffer{}
	s := httptest.NewTLSServer(handler(log))
	t.Cleanup(s.Close)
	return s, log
}

func TestEcho_AnswersTheHeadersItReceivedAndLogsTheAuthorization(t *testing.T) {
	s, log := serve(t)
	req, err := http.NewRequest(http.MethodGet, s.URL+"/echo", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer value-1")
	req.Header.Set("X-Token", "t")

	res, err := s.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Contains(t, string(body), "Authorization: Bearer value-1\n")
	assert.Contains(t, string(body), "X-Token: t\n")
	assert.Contains(t, log.String(), "naru945-echo: "+req.URL.Host+" GET /echo authorization=Bearer value-1\n")
}

func TestEcho_AnswersAnyOtherPath404(t *testing.T) {
	s, log := serve(t)
	for path, want := range map[string]int{"/echo": http.StatusOK, "/other": http.StatusNotFound, "/r.git/info/refs": http.StatusNotFound} {
		res, err := s.Client().Get(s.URL + path)
		require.NoError(t, err)
		_ = res.Body.Close()
		assert.Equal(t, want, res.StatusCode, path)
	}
	assert.Contains(t, log.String(), "GET /other authorization=\n", "a request is logged whatever it is answered")
}

func TestComplete_AnswersAChatCompletionWithItsUsage(t *testing.T) {
	s, log := serve(t)
	req, err := http.NewRequest(http.MethodPost, s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer key-1")
	res, err := s.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Contains(t, string(body), `"usage":`+CompletionUsage)
	assert.Contains(t, log.String(), "naru945-echo: "+req.URL.Host+" POST /v1/chat/completions authorization=Bearer key-1\n")

	res, err = s.Client().Get(s.URL + "/v1/chat/completions")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusNotFound, res.StatusCode, "a GET is no completion")
}

// TestAdvertise_GitListsTheRefsOverHTTPS runs the git of the test host against the server, as the
// scenario runs Debian's in a Machine.
func TestAdvertise_GitListsTheRefsOverHTTPS(t *testing.T) {
	s, log := serve(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0o644))

	cmd := exec.Command("git", "-c", "http.extraHeader=Authorization: Bearer value-2", "ls-remote", s.URL+"/repo.git")
	cmd.Env = append(os.Environ(), "GIT_SSL_CAINFO="+ca, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	assert.Equal(t, repoHead+"\tHEAD\n"+repoHead+"\trefs/heads/main\n", string(out))
	assert.Contains(t, log.String(), " GET /repo.git/info/refs authorization=Bearer value-2\n")
}

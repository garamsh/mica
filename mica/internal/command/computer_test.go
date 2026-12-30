package command_test

import (
	"bufio"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computerfake"
	"github.com/garamsh/mica/mica/internal/command"
)

func write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

func TestComputerScreen_ServesThePageUntilItIsInterrupted(t *testing.T) {
	roles := make(chan computerv1alpha1.Role, 16)
	computer := computerfake.New(computerfake.Options{Callers: map[string]computerfake.Caller{"secret": {Name: "alice", Actor: "bot"}}, Policy: func(a computerfake.Ask) computerfake.Decision {
		if a.Action == computerapi.ActionRoleAssume {
			roles <- a.Role
		}
		return computerfake.Allow
	}})
	t.Cleanup(computer.Close)
	srv := httptest.NewTLSServer(computer)
	t.Cleanup(srv.Close)
	ca := write(t, "ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))

	out, printed := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		err := command.Run([]string{"computer", "screen", "--url", srv.URL, "--ca-file", ca, "--token-file", write(t, "token", "secret\n"), "--role", "agent"}, printed, io.Discard)
		_ = printed.CloseWithError(io.EOF)
		ended <- err
	}()
	url, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		require.NoError(t, <-ended)
	}
	url = strings.TrimSpace(url)
	assert.Regexp(t, `^http://127\.0\.0\.1:\d+/\w{26}/$`, url)
	page, err := http.Get(url)
	require.NoError(t, err)
	b, err := io.ReadAll(page.Body)
	require.NoError(t, err)
	_ = page.Body.Close()
	assert.Contains(t, string(b), "<title>Screen</title>")
	ws, _, err := websocket.Dial(t.Context(), url+"session", nil)
	require.NoError(t, err)
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(1 << 24)
	kind, _, err := ws.Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, websocket.MessageBinary, kind, "it is a picture")
	assert.Equal(t, computerv1alpha1.Role_ROLE_AGENT, <-roles)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
	assert.NoError(t, <-ended)
	_, _, err = ws.Read(t.Context())
	assert.Error(t, err)
}

func TestComputerScreen_RefusesWhatItCannotServe(t *testing.T) {
	url := "https://node-1.example.com:8443/v1/namespaces/a/sandboxes/b"
	empty := write(t, "empty", "\n")
	for name, c := range map[string]struct {
		args []string
		says string
	}{
		"no URL":                      {nil, "--url"},
		"a URL that is not encrypted": {[]string{"--url", "http://node-1/"}, "does not begin with https://"},
		"a socket with https":         {[]string{"--url", url, "--socket", "/run/s"}, "does not begin with http://"},
		"another role":                {[]string{"--url", url, "--role", "root"}, "not person or agent"},
		"no time":                     {[]string{"--url", url, "--still", "0s"}, "above 0"},
		"an empty token":              {[]string{"--url", url, "--token-file", empty}, "is empty"},
		"no token":                    {[]string{"--url", url, "--token-file", empty + "-not"}, "no such file"},
		"no authority":                {[]string{"--url", url, "--ca-file", empty}, "has no certificate"},
		"a certificate without a key": {[]string{"--url", url, "--cert-file", empty}, "--key-file"},
		"an address of the network":   {[]string{"--url", url, "--listen", "0.0.0.0:0"}, "not an address of this machine alone"},
		"an argument":                 {[]string{"--url", url, "more"}, "0 argument(s) expected"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := run(t, append([]string{"computer", "screen"}, c.args...)...)
			assert.ErrorContains(t, err, c.says)
		})
	}
}

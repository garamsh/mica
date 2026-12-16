package gateway_test

import (
	"bufio"
	"context"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/egress/internal/ca"
	"github.com/garamsh/mvmd/egress/internal/gateway"
	"github.com/garamsh/mvmd/lib/egressapi"
)

// The ids of the socket workspaces of the tests.
const (
	wsA = "aaaaaaaaaaaaaaaa"
	wsB = "bbbbbbbbbbbbbbbb"
)

// socketDir returns a directory, mode 0700, short enough for a socket path within
// egressapi.MaxSocketPath, which a test's own TempDir may not be.
func socketDir(t *testing.T) string {
	d, err := os.MkdirTemp("", "egw")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// socketWorkspace is the workspace id known by its two sockets in dir, reaching hosts.
func socketWorkspace(dir, id string, hosts ...string) egressapi.Workspace {
	return egressapi.Workspace{ID: id, Socket: filepath.Join(dir, id+".proxy"), LLMSocket: filepath.Join(dir, id+".llm"), Hosts: hosts}
}

// socketTable is a table of the workspaces ws and no listen address.
func socketTable(ws ...egressapi.Workspace) egressapi.Table {
	return egressapi.Table{Forbidden: []netip.Prefix{netip.MustParsePrefix("10.88.0.0/16")}, Workspaces: ws}
}

// sendOn writes raw to the socket at path and returns the answer, and the connection with what is
// left of it to read.
func sendOn(t *testing.T, path, raw string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(c, raw)
	require.NoError(t, err)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	require.NoError(t, err)
	return resp, c, br
}

// connectOn sends a CONNECT to target on the socket at path and returns the answer's status.
func connectOn(t *testing.T, path, target string) int {
	t.Helper()
	resp, _, _ := sendOn(t, path, connectTo(target))
	return resp.StatusCode
}

// unixTransport is a transport that reaches every address at the socket at path.
func unixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
}

// proxyOn returns a client whose proxy is the socket at path.
func proxyOn(path string) *http.Client {
	tr := unixTransport(path)
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "gateway"})
	return &http.Client{Timeout: 10 * time.Second, Transport: tr}
}

// llmOn sends a request for model to the secret name on the LLM socket at path, with the
// placeholder in x-api-key.
func llmOn(t *testing.T, path, name, model string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://gateway/llm/"+name+"/v1/messages",
		strings.NewReader(`{"model":"`+model+`","messages":[]}`))
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", llmPlaceholder)
	resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: unixTransport(path)}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestSockets_EachWorkspaceReachesOnlyItsHostsAndPutsInOnlyItsSecret(t *testing.T) {
	f := newFixture(t)
	is := newIssuer(t)
	f.roots.AddCert(is.cert)
	f.names["api.github.com"] = []netip.Addr{publicAddr}
	f.names["api.example.com"] = []netip.Addr{publicAddr2}
	f.targets[publicAddr2] = f.upstream.Addr().String()
	f.serveEchoTLS(is, "api.github.com")
	dir := socketDir(t)
	a := socketWorkspace(dir, wsA, "api.github.com", "api.example.com")
	b := socketWorkspace(dir, wsB, "api.github.com")
	alice, bob := egressapi.SecretRef{Caller: "alice", Name: "github"}, egressapi.SecretRef{Caller: "bob", Name: "github"}
	a.Bindings = []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: alice}}
	b.Bindings = []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: bob}}
	table := socketTable(a, b)
	table.Secrets = []egressapi.Secret{secret{Value: marker + "alice"}.seal(alice, "api.github.com"), secret{Value: marker + "bob"}.seal(bob, "api.github.com")}
	require.NoError(t, f.gw.SetTable(table))

	assert.Empty(t, f.listens, "a table of sockets alone opens no TCP listener")
	assert.Empty(t, f.llmListeners, "nor a TCP LLM listener")
	h := f.gw.Health()
	assert.Equal(t, egressapi.Health{Table: true, Workspaces: 2}, h)

	assert.Equal(t, http.StatusOK, connectOn(t, a.Socket, "api.example.com:443"), "a's own host")
	assert.Equal(t, http.StatusForbidden, connectOn(t, b.Socket, "api.example.com:443"), "a's host, which b does not name")
	line := f.waitLine("egress refused")
	assert.Equal(t, wsB, line["workspace"])
	assert.Equal(t, b.Socket, line["socket"])
	assert.NotContains(t, line, "source", "a socket's connection has no source address to record")

	for _, w := range []struct {
		ws    egressapi.Workspace
		value string
	}{{a, marker + "alice"}, {b, marker + "bob"}} {
		status, e, raw := do(t, proxyOn(w.ws.Socket), newRequest(t, http.MethodGet, "http://api.github.com/user", "", "Authorization", "Bearer GH_TOKEN"))
		require.Equal(t, http.StatusOK, status, "%s: %s", w.ws.ID, raw)
		assert.Equal(t, "Bearer "+w.value, e.Header.Get("Authorization"), "%s gets its own secret's value put in", w.ws.ID)
	}
	for i, l := range strings.Split(f.log.String(), "\n") {
		assert.NotContains(t, l, marker, "log line %d holds a secret's value", i)
	}
}

func TestSockets_EachWorkspaceSpendsOnlyItsOwnLLMLimits(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{"usage":{"input_tokens":1,"output_tokens":1}}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	dir := socketDir(t)
	a, b := socketWorkspace(dir, wsA, "api.anthropic.com"), socketWorkspace(dir, wsB, "api.anthropic.com")
	alice, bob := egressapi.SecretRef{Caller: "alice", Name: "claude"}, egressapi.SecretRef{Caller: "bob", Name: "claude"}
	a.Bindings = []egressapi.Binding{{Placeholder: llmPlaceholder, Secret: alice}}
	b.Bindings = []egressapi.Binding{{Placeholder: llmPlaceholder, Secret: bob}}
	llm := func(perMinute int64) *egressapi.LLM {
		return &egressapi.LLM{Provider: egressapi.LLMAnthropic, AllowedModels: []string{"m-a"}, Limits: egressapi.LLMLimits{RequestsPerMinute: perMinute}}
	}
	table := socketTable(a, b)
	table.Secrets = []egressapi.Secret{
		secret{Value: llmKey + "-alice", Provider: egressapi.ProviderLLM, LLM: llm(1)}.seal(alice, "api.anthropic.com"),
		secret{Value: llmKey + "-bob", Provider: egressapi.ProviderLLM, LLM: llm(2)}.seal(bob, "api.anthropic.com"),
	}
	f.setNow(time.Date(2026, 12, 16, 10, 0, 15, 0, time.UTC))
	require.NoError(t, f.gw.SetTable(table))

	assert.Equal(t, http.StatusOK, llmOn(t, a.LLMSocket, "claude", "m-a").StatusCode, "a's one request of the minute")
	assert.Equal(t, http.StatusTooManyRequests, llmOn(t, a.LLMSocket, "claude", "m-a").StatusCode, "a's second, past its limit of 1")
	assert.Equal(t, http.StatusOK, llmOn(t, b.LLMSocket, "claude", "m-a").StatusCode, "b's first, which a's spending does not count")
	assert.Equal(t, http.StatusOK, llmOn(t, b.LLMSocket, "claude", "m-a").StatusCode, "b's second, within its limit of 2")
	sent := u.sent()
	require.Len(t, sent, 3)
	assert.Equal(t, llmKey+"-alice", sent[0].Header.Get("X-Api-Key"), "a's key went with a's request")
	assert.Equal(t, llmKey+"-bob", sent[1].Header.Get("X-Api-Key"), "b's key went with b's")

	assert.Equal(t, http.StatusBadRequest, llmOn(t, a.Socket, "claude", "m-a").StatusCode,
		"the proxy socket is no LLM listener: it reads the request as a proxy's and refuses a path in origin form")
}

func TestSockets_ATableMixingSourcesAndSocketsServesBoth(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	f.names["github.com"] = []netip.Addr{publicAddr2}
	dir := socketDir(t)
	table := table("api.example.com")
	table.Workspaces = append(table.Workspaces, socketWorkspace(dir, wsA, "github.com"))
	require.NoError(t, f.gw.SetTable(table))

	require.Len(t, f.listens, 1, "a source workspace needs the TCP listener")
	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the source workspace over TCP")
	resp, _, _ = f.send(connectTo("github.com:443"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "the socket workspace's host is not the source workspace's")
	assert.Equal(t, http.StatusOK, connectOn(t, table.Workspaces[1].Socket, "github.com:443"), "the socket workspace on its socket")
	assert.Equal(t, http.StatusForbidden, connectOn(t, table.Workspaces[1].Socket, "api.example.com:443"),
		"a connection on a socket is the socket's workspace, whatever its address")

	// The next table drops the source workspace: its TCP listener closes.
	require.NoError(t, f.gw.SetTable(socketTable(table.Workspaces[1])))
	_, err := net.DialTimeout("tcp", f.gatewayAddr(), time.Second)
	assert.Error(t, err, "a table with no listen address closes the TCP listener")
	assert.Len(t, f.listens, 1, "and opens no other")
	assert.Equal(t, http.StatusOK, connectOn(t, table.Workspaces[1].Socket, "github.com:443"), "control: the socket goes on")
}

func TestListenUnix_MakesTheSocket0600AndRemovesOnlyASocketLeftBehind(t *testing.T) {
	dir := socketDir(t)
	path := filepath.Join(dir, "s")
	stale, err := net.Listen("unix", path)
	require.NoError(t, err)
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	_, err = os.Lstat(path)
	require.NoError(t, err, "setup: a socket is left behind")

	l, err := gateway.ListenUnix(path)
	require.NoError(t, err, "a socket left behind is replaced")
	t.Cleanup(func() { _ = l.Close() })
	fi, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSocket, fi.Mode().Type())
	assert.Equal(t, fs.FileMode(0o600), fi.Mode().Perm())

	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, []byte("kept"), 0o600))
	_, err = gateway.ListenUnix(file)
	require.Error(t, err, "a file that is no socket is refused")
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "kept", string(b), "and not removed")
}

func TestSockets_ATableAddsAndDropsSocketsAndKeepsAnUnchangedSocketsTunnel(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	dir := socketDir(t)
	a, b := socketWorkspace(dir, wsA, "api.example.com"), socketWorkspace(dir, wsB, "api.example.com")
	require.NoError(t, f.gw.SetTable(socketTable(a)))

	resp, c, br := sendOn(t, a.Socket, connectTo("api.example.com:443"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	ping := func(what string) {
		t.Helper()
		_, err := io.WriteString(c, "ping")
		require.NoError(t, err, what)
		got := make([]byte, 4)
		_, err = io.ReadFull(br, got)
		require.NoError(t, err, what)
		assert.Equal(t, "ping", string(got), what)
	}
	ping("the tunnel under the first table")

	require.NoError(t, f.gw.SetTable(socketTable(a, b)))
	ping("a's tunnel goes on after a table adds b")
	assert.Equal(t, http.StatusOK, connectOn(t, b.Socket, "api.example.com:443"), "b's added socket")
	for _, p := range []string{b.Socket, b.LLMSocket} {
		fi, err := os.Lstat(p)
		require.NoError(t, err, p)
		assert.Equal(t, fs.FileMode(0o600), fi.Mode().Perm(), p)
	}

	require.NoError(t, f.gw.SetTable(socketTable(b)))
	for _, p := range []string{a.Socket, a.LLMSocket} {
		_, err := os.Lstat(p)
		assert.ErrorIs(t, err, fs.ErrNotExist, "a table that drops a removes its socket %s", p)
	}
	assert.Equal(t, http.StatusOK, connectOn(t, b.Socket, "api.example.com:443"), "control: b's socket stays")

	require.NoError(t, f.gw.Close())
	for _, p := range []string{b.Socket, b.LLMSocket} {
		_, err := os.Lstat(p)
		assert.ErrorIs(t, err, fs.ErrNotExist, "Close removes the socket %s", p)
	}
}

func TestSockets_KeepTheTableAndListenersWhenASocketCannotBeOpened(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	dir := socketDir(t)
	a := socketWorkspace(dir, wsA, "api.example.com")
	require.NoError(t, f.gw.SetTable(socketTable(a)))

	b := socketWorkspace(dir, wsB, "api.example.com")
	// No such directory; the gateway opens sockets in the order of their paths, so b's LLM socket,
	// whose path sorts before this one, is opened before this one fails.
	b.Socket = filepath.Join(dir, "missing", "b.proxy")
	require.Less(t, b.LLMSocket, b.Socket, "setup: b's LLM socket is opened first")
	err := f.gw.SetTable(socketTable(a, b))
	require.Error(t, err)
	assert.NotErrorIs(t, err, gateway.ErrInvalid, "the table checked; its socket could not be opened")
	_, err = os.Lstat(b.LLMSocket)
	assert.ErrorIs(t, err, fs.ErrNotExist, "b's LLM socket, opened before the failure, is closed again")
	assert.Equal(t, 1, f.gw.Health().Workspaces, "the table before is kept")
	assert.Equal(t, http.StatusOK, connectOn(t, a.Socket, "api.example.com:443"), "and a's socket with it")

	b = socketWorkspace(dir, wsB, "api.example.com")
	require.NoError(t, f.gw.SetTable(socketTable(a, b)), "control: b with a socket that can be opened")
	assert.Equal(t, http.StatusOK, connectOn(t, b.Socket, "api.example.com:443"))
}

func TestSockets_RefuseAPathTheTableBeforeGaveToAnotherWorkspace(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	f.names["github.com"] = []netip.Addr{publicAddr2}
	dir := socketDir(t)
	a := socketWorkspace(dir, wsA, "api.example.com")
	require.NoError(t, f.gw.SetTable(socketTable(a)))

	taker := socketWorkspace(dir, wsB, "github.com")
	taker.Socket = a.Socket
	err := f.gw.SetTable(socketTable(taker))
	require.ErrorIs(t, err, gateway.ErrInvalid, "b takes a's proxy socket in the very next table")
	swapped := a
	swapped.Socket, swapped.LLMSocket = a.LLMSocket, a.Socket
	require.ErrorIs(t, f.gw.SetTable(socketTable(swapped)), gateway.ErrInvalid, "a's two sockets change listeners")
	assert.Equal(t, http.StatusOK, connectOn(t, a.Socket, "api.example.com:443"), "the table before is kept")
	assert.Equal(t, http.StatusForbidden, connectOn(t, a.Socket, "github.com:443"))

	require.NoError(t, f.gw.SetTable(socketTable(socketWorkspace(dir, wsB, "github.com"))),
		"control: b with its own sockets, in a table that drops a")
	require.NoError(t, f.gw.SetTable(socketTable(socketWorkspace(dir, wsB, "github.com"), onTheOldSocketsOfA(dir))),
		"a path is taken once a table between dropped it")
	assert.Equal(t, http.StatusOK, connectOn(t, a.Socket, "github.com:443"), "a's old path is now c's")
}

// onTheOldSocketsOfA is the workspace c on a's old sockets in dir, reaching github.com.
func onTheOldSocketsOfA(dir string) egressapi.Workspace {
	c := socketWorkspace(dir, "cccccccccccccccc", "github.com")
	c.Socket, c.LLMSocket = filepath.Join(dir, wsA+".proxy"), filepath.Join(dir, wsA+".llm")
	return c
}

func TestSockets_RefuseTheControlSocketsPath(t *testing.T) {
	dir := socketDir(t)
	control := filepath.Join(dir, "control.sock")
	gw := gateway.New(gateway.Config{Authorities: ca.NewStore(t.TempDir()), ControlSocket: control})
	t.Cleanup(func() { _ = gw.Close() })
	a := socketWorkspace(dir, wsA)
	a.LLMSocket = control
	require.ErrorIs(t, gw.SetTable(socketTable(a)), gateway.ErrInvalid)
	_, err := os.Lstat(a.Socket)
	assert.ErrorIs(t, err, fs.ErrNotExist, "nothing is opened for a refused table")
	require.NoError(t, gw.SetTable(socketTable(socketWorkspace(dir, wsA))), "control: a's own sockets")
}

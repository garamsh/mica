package node

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// namespaceAuthz allows each caller the port actions on the Sandboxes of its
// own namespace alone, as a decision server would a workspace's owner.
type namespaceAuthz struct {
	owns       map[string]string
	properties []map[string]string
}

func (a *namespaceAuthz) Authorize(_ context.Context, access Access) (bool, error) {
	a.properties = append(a.properties, access.ActionProperties)
	return a.owns[access.Caller.Name] == access.Resource.Namespace, nil
}

const sandboxUID = "8f14e45f-ceea-467a-9575-0c2a2c1d7b10"

var testSandbox = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}

type portAPI struct {
	srv       *httptest.Server
	rt        *fakeRuntime
	shim      *Shim
	authz     *namespaceAuthz
	sandboxes *fakeSandboxes
}

// newPortAPI serves the node API over HTTP/1.1 and TLS, as a WebSocket's
// upgrade needs, with the template https://{port}-{sandbox}.preview.example/.
func newPortAPI(t *testing.T) *portAPI {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		testSandbox: {UID: sandboxUID, ResourceVersion: "1", Annotations: map[string]string{}},
	}}
	urls, err := nodeapi.ParseURLTemplate("https://{port}-{sandbox}.preview.example/")
	require.NoError(t, err)
	authz := &namespaceAuthz{owns: map[string]string{"alice": "team-a", "mallory": "team-b"}}
	api := NewNodeAPI(shim, bearerAuthn{}, authz, cleanPods(), PortOptions{Book: NewPortBook(sandboxes), URLs: urls}, testLog())
	api.guest.DialContext = unmarkedGuestDial
	srv := httptest.NewTLSServer(api)
	t.Cleanup(srv.Close)
	return &portAPI{srv: srv, rt: rt, shim: shim, authz: authz, sandboxes: sandboxes}
}

func (p *portAPI) annotation() (string, bool) {
	v, ok := p.sandboxes.objects[testSandbox].Annotations[AnnotationExposedPorts]
	return v, ok
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&v))
	return v
}

func previewURL(port int) string {
	return "https://" + strconv.Itoa(port) + "-8f14e45fceea467a95750c2a2c1d7b10.preview.example/"
}

func TestNodeAPIPortsExposeListAndClose(t *testing.T) {
	p := newPortAPI(t)
	resp := send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/5173", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.ExposedPort{Port: 5173, URL: previewURL(5173)}, decode[nodeapi.ExposedPort](t, resp))
	assert.Equal(t, map[string]string{nodeapi.PropertyPort: "5173"}, p.authz.properties[0], "the action carries the port")

	writes := p.sandboxes.writes
	resp = send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/5173", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.ExposedPort{Port: 5173, URL: previewURL(5173)}, decode[nodeapi.ExposedPort](t, resp), "the same expose answers the same")
	assert.Equal(t, writes, p.sandboxes.writes, "an exposed port is not written again")

	require.Equal(t, http.StatusOK, send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/80", "").StatusCode)
	value, _ := p.annotation()
	assert.Equal(t, "[80,5173]", value)

	resp = send(t, p.srv, http.MethodGet, "alice", sandboxPath+"/ports", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.PortList{Ports: []nodeapi.ExposedPort{{Port: 80, URL: previewURL(80)}, {Port: 5173, URL: previewURL(5173)}}}, decode[nodeapi.PortList](t, resp))

	require.Equal(t, http.StatusNoContent, send(t, p.srv, http.MethodDelete, "alice", sandboxPath+"/ports/5173", "").StatusCode)
	value, _ = p.annotation()
	assert.Equal(t, "[80]", value)
	require.Equal(t, http.StatusNoContent, send(t, p.srv, http.MethodDelete, "alice", sandboxPath+"/ports/80", "").StatusCode)
	_, ok := p.annotation()
	assert.False(t, ok, "the annotation is taken off with the last port")
	require.Equal(t, http.StatusNoContent, send(t, p.srv, http.MethodDelete, "alice", sandboxPath+"/ports/80", "").StatusCode, "closing a closed port answers the same")

	resp = send(t, p.srv, http.MethodGet, "alice", sandboxPath+"/ports", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.PortList{Ports: []nodeapi.ExposedPort{}}, decode[nodeapi.PortList](t, resp))
}

func TestNodeAPIPortsAreReadBackAfterARestart(t *testing.T) {
	p := newPortAPI(t)
	p.sandboxes.objects[testSandbox].Annotations[AnnotationExposedPorts] = "[3000]"
	// A new PortBook is what a restarted node agent starts with.
	book := NewPortBook(p.sandboxes)
	e, err := book.exposed(t.Context(), testSandbox, "uid-1")
	require.NoError(t, err)
	assert.Equal(t, exposure{sandboxUID: sandboxUID, ports: []int{3000}}, e)

	resp := send(t, p.srv, http.MethodGet, "alice", sandboxPath+"/ports", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.PortList{Ports: []nodeapi.ExposedPort{{Port: 3000, URL: previewURL(3000)}}}, decode[nodeapi.PortList](t, resp))
}

func TestNodeAPIPortsWithoutATemplateAnswerNoURL(t *testing.T) {
	p := newPortAPI(t)
	api := NewNodeAPI(p.shim, bearerAuthn{}, p.authz, cleanPods(), PortOptions{Book: NewPortBook(p.sandboxes)}, testLog())
	api.guest.DialContext = unmarkedGuestDial
	srv := httptest.NewTLSServer(api)
	t.Cleanup(srv.Close)
	resp := send(t, srv, http.MethodPut, "alice", sandboxPath+"/ports/8080", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, nodeapi.ExposedPort{Port: 8080}, decode[nodeapi.ExposedPort](t, resp), "the port is exposed without a URL")
	value, _ := p.annotation()
	assert.Equal(t, "[8080]", value)
}

func TestNodeAPIPortsProblems(t *testing.T) {
	p := newPortAPI(t)
	for _, tc := range []struct {
		name, method, caller, path string
		want                       nodeapi.ProblemName
	}{
		{"another's workspace", http.MethodPut, "mallory", sandboxPath + "/ports/5173", nodeapi.ProblemForbidden},
		{"another's listing", http.MethodGet, "mallory", sandboxPath + "/ports", nodeapi.ProblemForbidden},
		{"another's preview", http.MethodGet, "mallory", sandboxPath + "/ports/5173/proxy/", nodeapi.ProblemForbidden},
		{"port zero", http.MethodPut, "alice", sandboxPath + "/ports/0", nodeapi.ProblemInvalidRequest},
		{"port too high", http.MethodPut, "alice", sandboxPath + "/ports/65536", nodeapi.ProblemInvalidRequest},
		{"port not a number", http.MethodDelete, "alice", sandboxPath + "/ports/http", nodeapi.ProblemInvalidRequest},
		{"port not exposed", http.MethodGet, "alice", sandboxPath + "/ports/5173/proxy/", nodeapi.ProblemPortNotExposed},
		{"no VM here", http.MethodPut, "alice", "/v1/namespaces/team-a/sandboxes/other/ports/5173", nodeapi.ProblemSandboxNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := send(t, p.srv, tc.method, tc.caller, tc.path, "")
			assert.Equal(t, tc.want.Status(), resp.StatusCode)
			assert.Equal(t, tc.want.TypeURI(), problemOf(t, resp).Type)
		})
	}
	_, ok := p.annotation()
	assert.False(t, ok, "nothing refused was recorded")

	p.sandboxes.objects[testSandbox].Annotations[AnnotationExposedPorts] = `{"5173":true}`
	resp := send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/5173", "")
	assert.Equal(t, nodeapi.ProblemPortsUnavailable.TypeURI(), problemOf(t, resp).Type, "an annotation that is not a list of ports is not overwritten")

	delete(p.sandboxes.objects, testSandbox)
	resp = send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/5173", "")
	assert.Equal(t, nodeapi.ProblemSandboxNotFound.TypeURI(), problemOf(t, resp).Type, "a Pod with no Sandbox has nowhere to record a port")
}

// previewGuest serves, on a loopback port standing in for the VM's guest
// port, what each request carried at /echo and an upgrade at /ws that echoes
// each line back; it answers the port.
func previewGuest(t *testing.T) int {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{
			"method":        r.Method,
			"path":          r.URL.EscapedPath(),
			"query":         r.URL.RawQuery,
			"authorization": r.Header.Get("Authorization"),
			"forwardedHost": r.Header.Get("X-Forwarded-Host"),
			"dpop":          r.Header.Get("DPoP"),
			"body": func() string {
				b, _ := io.ReadAll(r.Body)
				return string(b)
			}(),
		})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Authorization") != "" {
			http.Error(w, "not a WebSocket upgrade without a credential", http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = rw.WriteString("echo " + line)
			_ = rw.Flush()
		}
	})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })
	return lis.Addr().(*net.TCPAddr).Port
}

func TestNodeAPIProxyWakesTheVMAndKeepsTheTokenFromTheGuest(t *testing.T) {
	p := newPortAPI(t)
	port := previewGuest(t)
	proxy := sandboxPath + "/ports/" + strconv.Itoa(port) + "/proxy"
	require.Equal(t, http.StatusOK, send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/"+strconv.Itoa(port), "").StatusCode)
	p.rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	p.shim.sleep.paused("pod-1", "no use for 10m0s")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.srv.URL+proxy+"/src/a%2Fb.ts?import&t=1", strings.NewReader("payload"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer alice")
	req.Header.Set("DPoP", "proof")
	req.Header.Set("X-Forwarded-Host", "5173-x.preview.example")
	resp, err := p.srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := decode[map[string]string](t, resp)
	assert.Equal(t, map[string]string{
		"method": "POST", "path": "/src/a%2Fb.ts", "query": "import&t=1", "authorization": "", "dpop": "",
		"forwardedHost": "5173-x.preview.example", "body": "payload",
	}, got, "the request reaches the guest port as sent, without the caller's token")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, p.rt.state("pod-1"), "the request woke the VM")
	assert.True(t, slices.ContainsFunc(p.authz.properties, func(m map[string]string) bool {
		return m[nodeapi.PropertyPort] == strconv.Itoa(port)
	}))

	require.Equal(t, http.StatusNoContent, send(t, p.srv, http.MethodDelete, "alice", sandboxPath+"/ports/"+strconv.Itoa(port), "").StatusCode)
	resp = send(t, p.srv, http.MethodGet, "alice", proxy+"/", "")
	assert.Equal(t, nodeapi.ProblemPortNotExposed.TypeURI(), problemOf(t, resp).Type, "a closed port is passed no more")
}

// TestNodeAPIProxyReachesAVMRestoredFromTheDisk passes requests to a VM that
// slept on the node's disk: the first restores it as a new Machine, and
// each, the next sent to that Machine, is a use of the VM under its
// container's id, as the idle pauser and the DiskSleeper read it.
func TestNodeAPIProxyReachesAVMRestoredFromTheDisk(t *testing.T) {
	p := newPortAPI(t)
	clock := newTestClock()
	p.shim.sleep.now = clock.now
	port := previewGuest(t)
	require.Equal(t, http.StatusOK, send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/"+strconv.Itoa(port), "").StatusCode)
	sendToDisk(t, p.rt, p.shim)

	for i := range 2 {
		clock.advance(10 * time.Minute)
		resp := send(t, p.srv, http.MethodGet, "alice", sandboxPath+"/ports/"+strconv.Itoa(port)+"/proxy/app", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/app", decode[map[string]string](t, resp)["path"], "request %d reaches the guest port", i)
		assert.Equal(t, time.Duration(0), p.shim.sleep.idleFor("pod-1"), "request %d is a use of the VM under its container's id", i)
		_, held := openUses(p.shim, "pod-1-r1")
		assert.False(t, held, "the book knows the VM by no Machine's id")
	}
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, p.rt.state("pod-1-r1"), "the first request restored the VM")
	assert.Equal(t, "pod-1-r1", record(t, p.shim, "pod-1").MachineID)
}

func TestNodeAPIProxyToAPortNothingListensOn(t *testing.T) {
	p := newPortAPI(t)
	port := freePort(t)
	require.Equal(t, http.StatusOK, send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/"+strconv.Itoa(port), "").StatusCode)
	resp := send(t, p.srv, http.MethodGet, "alice", sandboxPath+"/ports/"+strconv.Itoa(port)+"/proxy/", "")
	assert.Equal(t, nodeapi.ProblemPortUnreachable.TypeURI(), problemOf(t, resp).Type)
}

func TestNodeAPIProxyPassesAWebSocket(t *testing.T) {
	p := newPortAPI(t)
	port := previewGuest(t)
	require.Equal(t, http.StatusOK, send(t, p.srv, http.MethodPut, "alice", sandboxPath+"/ports/"+strconv.Itoa(port), "").StatusCode)

	cfg := p.srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cfg.NextProtos = []string{"http/1.1"}
	conn, err := tls.Dial("tcp", p.srv.Listener.Addr().String(), cfg)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(conn, "GET "+sandboxPath+"/ports/"+strconv.Itoa(port)+"/proxy/ws HTTP/1.1\r\n"+
		"Host: node.example\r\nAuthorization: Bearer alice\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	require.NoError(t, err)
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	for _, msg := range []string{"hello\n", "again\n"} {
		_, err = io.WriteString(conn, msg)
		require.NoError(t, err)
		reply, err := r.ReadString('\n')
		require.NoError(t, err)
		assert.Equal(t, "echo "+msg, reply, "the upgraded connection reaches the guest both ways")
	}
	assert.Equal(t, time.Duration(0), p.shim.sleep.idleFor("pod-1"), "an open WebSocket is a use of the VM")
}

// heldSandboxes holds the first Sandbox read, answering what it read before
// it was held, until release is closed.
type heldSandboxes struct {
	*fakeSandboxes
	mu      sync.Mutex
	first   bool
	held    chan struct{}
	release chan struct{}
}

func (h *heldSandboxes) Sandbox(ctx context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	h.mu.Lock()
	obj, err := h.fakeSandboxes.Sandbox(ctx, ref)
	first := !h.first
	h.first = true
	h.mu.Unlock()
	if first {
		close(h.held)
		<-h.release
	}
	return obj, err
}

func (h *heldSandboxes) SetAnnotation(ctx context.Context, ref nodeapi.Sandbox, rv, key string, value *string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakeSandboxes.SetAnnotation(ctx, ref, rv, key, value)
}

// A port exposed while a Pod's first read of its ports is under way stays
// known: the read, older than the change, does not overwrite it. The setup
// checks that the read answered what it read before the change.
func TestAnExposeDuringTheFirstReadIsKept(t *testing.T) {
	p := newPortAPI(t)
	sandboxes := &heldSandboxes{fakeSandboxes: p.sandboxes, held: make(chan struct{}), release: make(chan struct{})}
	book := NewPortBook(sandboxes)

	read := make(chan exposure, 1)
	go func() {
		e, err := book.exposed(t.Context(), testSandbox, "uid-1")
		assert.NoError(t, err)
		read <- e
	}()
	<-sandboxes.held
	set := make(chan error, 1)
	go func() {
		_, err := book.set(t.Context(), testSandbox, "uid-1", 8080, true)
		set <- err
	}()
	time.Sleep(50 * time.Millisecond) // the expose is made, or waits on the read
	close(sandboxes.release)
	require.Empty(t, (<-read).ports, "the setup: the first read answers what it read before the expose")
	require.NoError(t, <-set)

	e, err := book.exposed(t.Context(), testSandbox, "uid-1")
	require.NoError(t, err)
	assert.Equal(t, []int{8080}, e.ports)
}

// unmarkedGuestDial stands in for the node API's marked dial, which needs
// CAP_NET_ADMIN, where the guest is a loopback port no rule guards.
func unmarkedGuestDial(ctx context.Context, _, address string) (net.Conn, error) {
	return dialUnmarked(ctx, address)
}

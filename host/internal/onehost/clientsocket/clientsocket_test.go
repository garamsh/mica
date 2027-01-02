package clientsocket_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/clientsocket"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/hostapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

const wait = 10 * time.Second

var (
	one = hostapi.Computer{Namespace: "default", Name: "one"}
	two = hostapi.Computer{Namespace: "default", Name: "two"}
)

// host is a directory of sockets, and where they are served. Its calls answer
// the caller's name; /take takes the connection and repeats what it reads, and
// /hold answers once released is closed.
type host struct {
	t           *testing.T
	dir, served string
	sockets     *clientsocket.Sockets
	holding     chan struct{}
	released    chan struct{}
}

func newHost(t *testing.T) *host {
	t.Helper()
	// The path of a Unix socket has 107 bytes at most.
	dir, err := os.MkdirTemp("", "sockets")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &host{
		t: t, dir: filepath.Join(dir, "objects"), served: filepath.Join(dir, "served"),
		holding: make(chan struct{}, 1), released: make(chan struct{}),
	}
	h.start()
	t.Cleanup(func() { h.sockets.Close() })
	return h
}

// start serves the sockets as a start of mica-host does.
func (h *host) start() {
	h.t.Helper()
	sockets, err := clientsocket.Open(h.dir, h.served, slog.New(slog.DiscardHandler))
	require.NoError(h.t, err)
	h.sockets = sockets
	require.NoError(h.t, sockets.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := sockets.Authenticate(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/take":
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(h.t, err) {
				_, _ = io.WriteString(conn, "taken\n")
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}
		case "/hold":
			h.holding <- struct{}{}
			<-h.released
			fallthrough
		default:
			_, _ = fmt.Fprint(w, r.Proto+" "+caller.Name)
		}
	})))
}

func (h *host) put(socket hostapi.Socket) hostapi.Socket {
	h.t.Helper()
	kept, _, err := h.sockets.Put(socket)
	require.NoError(h.t, err)
	return kept
}

func (h *host) dial(name string) net.Conn {
	h.t.Helper()
	conn, err := net.Dial("unix", filepath.Join(h.served, name, "computer.sock"))
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// client answers a client that opens every connection with dial.
func client(protocol func(*http.Protocols), dial func() (net.Conn, error)) *http.Client {
	protocols := new(http.Protocols)
	protocol(protocols)
	return &http.Client{Timeout: wait, Transport: &http.Transport{
		Protocols:   protocols,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return dial() },
	}}
}

func http1(p *http.Protocols) { p.SetHTTP1(true) }
func http2(p *http.Protocols) { p.SetUnencryptedHTTP2(true) }

// over is a client whose one connection is conn.
func over(protocol func(*http.Protocols), conn net.Conn) *http.Client {
	dialed := false
	return client(protocol, func() (net.Conn, error) {
		if dialed {
			return nil, net.ErrClosed
		}
		dialed = true
		return conn, nil
	})
}

func answer(t *testing.T, c *http.Client) string {
	t.Helper()
	resp, err := c.Get("http://computer/")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// ask answers what a new connection of the socket named is told.
func (h *host) ask(name string) string {
	h.t.Helper()
	conn := h.dial(name)
	defer conn.Close()
	return answer(h.t, over(http1, conn))
}

// take takes the connection, as a session does.
func take(t *testing.T, conn net.Conn) {
	t.Helper()
	_, err := io.WriteString(conn, "GET /take HTTP/1.1\r\nHost: computer\r\n\r\n")
	require.NoError(t, err)
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "taken\n", line)
}

func ended(t *testing.T, conn net.Conn, which string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		// Its client saw the end, and closed it.
		require.ErrorIs(t, err, net.ErrClosed)
		return
	}
	_, err := io.Copy(io.Discard, conn)
	assert.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the connection that %s did not end", which)
}

func (h *host) owned(name string, mode fs.FileMode, user, group int) {
	h.t.Helper()
	info, err := os.Stat(filepath.Join(h.served, name, "computer.sock"))
	require.NoError(h.t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(h.t, ok)
	assert.Equal(h.t, mode, info.Mode().Perm())
	assert.Equal(h.t, []int{user, group}, []int{int(stat.Uid), int(stat.Gid)})
}

func TestPut_ServesASocketAndAnswersWhereItIs(t *testing.T) {
	h := newHost(t)
	asked := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}, Roles: []string{computerapi.RoleAgent}, Path: "/etc/passwd"}
	kept, made, err := h.sockets.Put(asked)
	require.NoError(t, err)
	assert.True(t, made)
	want := asked
	want.Path = filepath.Join(h.served, "box", "computer.sock")
	assert.Equal(t, want, kept)
	got, err := h.sockets.Get("box")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	raw, err := os.ReadFile(filepath.Join(h.dir, "box.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "passwd")
	assert.Equal(t, "HTTP/1.1 box", h.ask("box"))
	assert.Equal(t, "HTTP/2.0 box", answer(t, over(http2, h.dial("box"))))

	h.put(hostapi.Socket{Name: "a", Computers: []hostapi.Computer{one, two}})
	var names []string
	for _, socket := range h.sockets.List() {
		names = append(names, socket.Name)
	}
	assert.Equal(t, []string{"a", "box"}, names)
	assert.Equal(t, "HTTP/1.1 a", h.ask("a"))

	_, err = h.sockets.Get("other")
	require.ErrorIs(t, err, clientsocket.ErrNotFound)
}

func TestPut_RefusesWhatNoSocketCouldBe(t *testing.T) {
	h := newHost(t)
	// The longest name a label may have does not fit below this directory.
	h.sockets.Close()
	h.served = filepath.Join(h.served, strings.Repeat("d", 20))
	h.start()
	for name, tc := range map[string]struct {
		change func(*hostapi.Socket)
		want   string
	}{
		"no name":           {func(s *hostapi.Socket) { s.Name = "" }, "name: "},
		"a path for a name": {func(s *hostapi.Socket) { s.Name = "../up" }, "name: "},
		"a path too long":   {func(s *hostapi.Socket) { s.Name = strings.Repeat("n", 63) }, "longer than the 107 bytes"},
		"no computer":       {func(s *hostapi.Socket) { s.Computers = nil }, "computers: the socket opens none"},
		"a pattern":         {func(s *hostapi.Socket) { s.Computers[0].Name = "*" }, "computers[0]: "},
		"no namespace":      {func(s *hostapi.Socket) { s.Computers[0].Namespace = "" }, "computers[0]: "},
		"another role":      {func(s *hostapi.Socket) { s.Roles = []string{computerapi.RolePerson, "root"} }, `roles[1]: "root"`},
		"no user's id":      {func(s *hostapi.Socket) { s.User = new(uint32(math.MaxUint32)) }, "user: 4294967295 is no id"},
		"no group's id":     {func(s *hostapi.Socket) { s.Group = new(uint32(math.MaxUint32)) }, "group: 4294967295 is no id"},
	} {
		t.Run(name, func(t *testing.T) {
			socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}}
			tc.change(&socket)
			_, _, err := h.sockets.Put(socket)
			var invalid *clientsocket.InvalidError
			require.ErrorAs(t, err, &invalid)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, h.sockets.List())
		})
	}
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}})
}

func TestPut_LetsOnlyItsUserAndGroupOpenTheSocket(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root gives a file to another user")
	}
	h := newHost(t)
	socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}}
	h.put(socket)
	h.owned("box", 0o600, 0, 0)
	for path, mode := range map[string]fs.FileMode{h.served: 0o711, filepath.Join(h.served, "box"): 0o755} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode().Perm(), path)
	}
	socket.User = new(uint32(1234))
	h.put(socket)
	h.owned("box", 0o600, 1234, 0)
	socket.Group = new(uint32(2345))
	h.put(socket)
	h.owned("box", 0o660, 1234, 2345)
	assert.Equal(t, "HTTP/1.1 box", h.ask("box"))
}

// connections opens one connection of each kind: one that called nothing, one
// that did, one of HTTP/2 and one that a session took.
func (h *host) connections(name string) map[string]net.Conn {
	h.t.Helper()
	conns := map[string]net.Conn{}
	for _, kind := range []string{"is new", "is idle", "is HTTP/2", "a session took"} {
		conns[kind] = h.dial(name)
	}
	idle, two := over(http1, conns["is idle"]), over(http2, conns["is HTTP/2"])
	for range 2 {
		require.Equal(h.t, "HTTP/1.1 "+name, answer(h.t, idle))
		require.Equal(h.t, "HTTP/2.0 "+name, answer(h.t, two))
	}
	take(h.t, conns["a session took"])
	return conns
}

// lives says that the connection of a session still carries.
func lives(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(wait)))
	_, err := io.WriteString(conn, "x")
	require.NoError(t, err)
	got := make([]byte, 1)
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	assert.Equal(t, "x", string(got))
}

func TestDelete_EndsTheConnectionsOfTheSocketAlone(t *testing.T) {
	h := newHost(t)
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}})
	h.put(hostapi.Socket{Name: "other", Computers: []hostapi.Computer{one}})
	conns, other := h.connections("box"), h.dial("other")
	take(t, other)

	require.NoError(t, h.sockets.Delete("box"))
	for which, conn := range conns {
		ended(t, conn, which)
	}
	lives(t, other)
	_, err := h.sockets.Get("box")
	require.ErrorIs(t, err, clientsocket.ErrNotFound)
	require.NoDirExists(t, filepath.Join(h.served, "box"))
	require.NoFileExists(t, filepath.Join(h.dir, "box.json"))
	require.ErrorIs(t, h.sockets.Delete("box"), clientsocket.ErrNotFound)
}

func TestPut_EndsTheConnectionsWhereAnotherMayOpenTheSocket(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root gives a file to another user")
	}
	h := newHost(t)
	socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}}
	h.put(socket)
	for _, change := range []func(){func() { socket.User = new(uint32(1234)) }, func() { socket.Group = new(uint32(2345)) }} {
		conns := h.connections("box")
		change()
		_, made, err := h.sockets.Put(socket)
		require.NoError(t, err)
		assert.False(t, made)
		for which, conn := range conns {
			ended(t, conn, which)
		}
	}
	kept := h.dial("box")
	take(t, kept)
	socket.Computers = []hostapi.Computer{two}
	h.put(socket)
	lives(t, kept)
}

// A connection that waits in a call while its socket is deleted is not the
// next one's of the name.
func TestAuthenticate_KnowsNoConnectionOfASocketThatIsGone(t *testing.T) {
	h := newHost(t)
	socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}}
	h.put(socket)
	asked := make(chan *http.Request, 1)
	h.sockets.Close()
	sockets, err := clientsocket.Open(h.dir, h.served, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(sockets.Close)
	require.NoError(t, sockets.Serve(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked <- r
		<-h.released
	})))
	t.Cleanup(func() { close(h.released) })
	_, err = io.WriteString(h.dial("box"), "GET / HTTP/1.1\r\nHost: computer\r\n\r\n")
	require.NoError(t, err)
	r := <-asked
	caller, err := sockets.Authenticate(r)
	require.NoError(t, err)
	require.Equal(t, node.Caller{Name: "box", Source: node.SourceSocket}, caller)

	require.NoError(t, sockets.Delete("box"))
	_, _, err = sockets.Put(socket)
	require.NoError(t, err)
	_, err = sockets.Authenticate(r)
	var unknown *node.AuthenticationError
	require.ErrorAs(t, err, &unknown)
	_, err = sockets.Authenticate(new(http.Request))
	require.ErrorAs(t, err, &unknown)
}

func TestAuthorize_OpensTheComputersAndTheRolesOfTheSocket(t *testing.T) {
	h := newHost(t)
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}, Roles: []string{computerapi.RoleAgent}})
	h.put(hostapi.Socket{Name: "other", Computers: []hostapi.Computer{two}, Roles: []string{computerapi.RolePerson}})
	h.put(hostapi.Socket{Name: "base", Computers: []hostapi.Computer{one, two}})
	box := node.Caller{Name: "box", Source: node.SourceSocket}
	allowed := func(caller node.Caller, c hostapi.Computer, role string) bool {
		t.Helper()
		ok, err := h.sockets.Authorize(t.Context(), node.Access{
			Caller: caller, Resource: node.Resource{Sandbox: nodeapi.Sandbox{Namespace: c.Namespace, Name: c.Name}, Role: role},
		})
		require.NoError(t, err)
		return ok
	}
	assert.True(t, allowed(box, one, ""))
	assert.True(t, allowed(box, one, computerapi.RoleAgent))
	assert.False(t, allowed(box, one, computerapi.RolePerson))
	assert.False(t, allowed(box, two, ""))
	assert.False(t, allowed(box, hostapi.Computer{Namespace: "other", Name: "one"}, ""))
	assert.False(t, allowed(node.Caller{Name: "base", Source: node.SourceSocket}, two, computerapi.RoleAgent), "no role is given that is not named")
	assert.False(t, allowed(node.Caller{Name: "box"}, one, ""), "a caller of another source has the socket's name")
	assert.False(t, allowed(node.Caller{Name: "none", Source: node.SourceSocket}, one, ""))

	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{two}})
	assert.False(t, allowed(box, one, ""))
	assert.True(t, allowed(box, two, ""))
}

func TestServe_ServesAgainWhatWasKeptAndClearsTheRest(t *testing.T) {
	h := newHost(t)
	socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}, Group: new(uint32(os.Getgid()))}
	h.put(socket)
	before, err := os.Stat(filepath.Join(h.served, "box"))
	require.NoError(t, err)
	h.sockets.Close()
	_, err = net.Dial("unix", filepath.Join(h.served, "box", "computer.sock"))
	require.Error(t, err)

	// What a crash leaves: a deleted socket's directory, and a write that was cut off.
	gone := filepath.Join(h.served, "gone")
	require.NoError(t, os.Mkdir(gone, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gone, "computer.sock"), nil, 0o600))
	theirs := filepath.Join(h.served, "theirs", "notes")
	require.NoError(t, os.Mkdir(filepath.Dir(theirs), 0o755))
	require.NoError(t, os.WriteFile(theirs, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(h.served, "box", "computer.sock"), nil, 0o600))

	h.start()
	assert.Equal(t, "HTTP/1.1 box", h.ask("box"))
	h.owned("box", 0o660, os.Getuid(), os.Getgid())
	after, err := os.Stat(filepath.Join(h.served, "box"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "a box that was given the directory has another")
	assert.NoDirExists(t, gone)
	assert.FileExists(t, theirs)
	require.Len(t, h.sockets.List(), 1)
	assert.Equal(t, socket.Computers, h.sockets.List()[0].Computers)
}

func TestServe_TakesNoDirectoryThatIsAnothers(t *testing.T) {
	h := newHost(t)
	h.sockets.Close()
	h.served = filepath.Join(filepath.Dir(h.served), "run")
	empty := filepath.Join(h.served, "another")
	require.NoError(t, os.MkdirAll(empty, 0o755))
	require.NoError(t, os.Chmod(h.served, 0o755))

	sockets, err := clientsocket.Open(h.dir, h.served, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	defer sockets.Close()
	require.ErrorContains(t, sockets.Serve(http.NotFoundHandler()), "has to be a directory of its own")
	assert.DirExists(t, empty)
	info, err := os.Stat(h.served)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o755), info.Mode().Perm())

	require.NoError(t, os.Remove(empty))
	h.start()
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}})
	assert.Equal(t, "HTTP/1.1 box", h.ask("box"), "an empty directory is there to be taken")
}

func TestOpen_RefusesAFileItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"no JSON":         {`{`, "box.json: unexpected end"},
		"another version": {`{"version": 2, "socket": {"name": "box"}}`, "version 2, and this release reads 1"},
		"another name":    {`{"version": 1, "socket": {"name": "other"}}`, `holds the socket "other"`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "box.json"), []byte(tc.content), 0o600))
			_, err := clientsocket.Open(dir, t.TempDir(), slog.New(slog.DiscardHandler))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestPut_LeavesTheSocketAsItWasWhereItCannotBeWritten(t *testing.T) {
	h := newHost(t)
	socket := hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}}
	kept := h.put(socket)
	// No file takes the place of a directory.
	require.NoError(t, os.Remove(filepath.Join(h.dir, "box.json")))
	require.NoError(t, os.MkdirAll(filepath.Join(h.dir, "box.json", "x"), 0o700))
	socket.User = new(uint32(os.Getuid()))
	_, _, err := h.sockets.Put(socket)
	require.Error(t, err)
	got, err := h.sockets.Get("box")
	require.NoError(t, err)
	assert.Equal(t, kept, got)
	assert.Equal(t, "HTTP/1.1 box", h.ask("box"))
	_, _, err = h.sockets.Put(hostapi.Socket{Name: "new", Computers: []hostapi.Computer{one}})
	require.NoError(t, err, "the directory of the sockets cannot be written at all")
}

// A call in progress is answered, and what does not end by itself is ended.
func TestClose_AnswersTheCallsInProgressAndEndsTheSessions(t *testing.T) {
	h := newHost(t)
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}})
	session, calling := h.dial("box"), h.dial("box")
	take(t, session)
	_, err := io.WriteString(calling, "GET /hold HTTP/1.1\r\nHost: computer\r\n\r\n")
	require.NoError(t, err)
	<-h.holding
	closed := make(chan struct{})
	go func() { h.sockets.Close(); close(closed) }()
	require.Eventually(t, func() bool {
		conn, err := net.Dial("unix", filepath.Join(h.served, "box", "computer.sock"))
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	}, wait, 10*time.Millisecond, "the socket is still served")
	close(h.released)
	resp, err := http.ReadResponse(bufio.NewReader(calling), nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	<-closed
	ended(t, session, "a session took")
}

func TestSockets_ForgetAConnectionThatEnded(t *testing.T) {
	h := newHost(t)
	h.put(hostapi.Socket{Name: "box", Computers: []hostapi.Computer{one}})
	conns := h.connections("box")
	require.Eventually(t, func() bool { return h.sockets.Followed() == len(conns) }, wait, time.Millisecond)
	for which, conn := range conns {
		left := h.sockets.Followed() - 1
		require.NoError(t, conn.Close())
		require.Eventually(t, func() bool { return h.sockets.Followed() == left }, wait, time.Millisecond, "the connection that %s", which)
	}
}

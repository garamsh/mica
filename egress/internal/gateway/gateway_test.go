package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/egress/internal/ca"
	"github.com/garamsh/mvmd/egress/internal/gateway"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// The addresses the tests' resolver answers. None is loopback, so the gateway's own check runs on
// them as in production; the injected dialer then carries an admitted one to an upstream on
// loopback.
var (
	publicAddr  = netip.MustParseAddr("192.0.2.10")
	publicAddr2 = netip.MustParseAddr("192.0.2.11")
	machineAddr = netip.MustParseAddr("10.88.0.5")
	hostAddr    = netip.MustParseAddr("198.51.100.7")
	loopback    = netip.MustParseAddr("127.0.0.1")
)

const workspaceID = "0123456789abcdef"

// fixture is a gateway whose listener, resolver, dialer and host addresses are the test's, with
// an echo upstream and the gateway's log captured.
type fixture struct {
	t        *testing.T
	gw       *gateway.Gateway
	log      *syncBuffer
	upstream net.Listener

	mu        sync.Mutex
	names     map[string][]netip.Addr
	resolves  []string
	dialed    []netip.AddrPort
	listens   []netip.Addr
	listeners []net.Listener
	failDial  map[netip.Addr]bool
	// target is where the injected dialer connects: the echo upstream unless a test sets another,
	// or targets names one for the address dialed.
	target  string
	targets map[netip.Addr]string
	// state is the gateway's state directory, and roots the trust store it verifies upstreams with.
	state string
	roots *x509.CertPool
	// keys are the private keys the gateway reads at each table, by ID: gatewayKey alone unless a
	// test places or takes away one, and keyErrs the key files it refused.
	keys    map[string]*ecdh.PrivateKey
	keyErrs []error
	// llmListeners are the LLM listeners the gateway opened, now is the time it counts at, the
	// clock's when zero, and tick when it logs the usage of the minutes that ended.
	llmListeners []net.Listener
	now          time.Time
	tick         chan time.Time
}

// gatewayKey is the key the tests seal a secret's value to unless they name another.
var gatewayKey = newKey()

func newKey() *ecdh.PrivateKey {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
}

// keyID is the ID of k's public key.
func keyID(k *ecdh.PrivateKey) string { return sealed.KeyID(k.PublicKey().Bytes()) }

// setKeys replaces the keys the gateway reads at its next table.
func (f *fixture) setKeys(keys ...*ecdh.PrivateKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = map[string]*ecdh.PrivateKey{}
	for _, k := range keys {
		f.keys[keyID(k)] = k
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines returns the log's lines, each decoded.
func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		out = append(out, m)
	}
	return out
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newFixture(t *testing.T) *fixture { return newFixtureIn(t, t.TempDir()) }

// newFixtureIn returns a fixture whose gateway keeps its CAs in state.
func newFixtureIn(t *testing.T, state string) *fixture {
	f := &fixture{t: t, log: &syncBuffer{}, names: map[string][]netip.Addr{}, failDial: map[netip.Addr]bool{}, targets: map[netip.Addr]string{},
		state: state, roots: x509.NewCertPool(), keys: map[string]*ecdh.PrivateKey{keyID(gatewayKey): gatewayKey}, tick: make(chan time.Time)}
	up, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f.upstream = up
	f.target = up.Addr().String()
	go echo(up)
	t.Cleanup(func() { _ = up.Close() })

	f.gw = gateway.New(gateway.Config{
		Authorities: ca.NewStore(state),
		Roots:       f.roots,
		Log:         slog.New(slog.NewJSONHandler(f.log, nil)),
		Listen: func(addr netip.Addr) (net.Listener, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.listens = append(f.listens, addr)
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				f.listeners = append(f.listeners, l)
			}
			return l, err
		},
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.resolves = append(f.resolves, host)
			addrs, ok := f.names[host]
			if !ok {
				return nil, errors.New("no such host")
			}
			return addrs, nil
		},
		Dial: func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
			f.mu.Lock()
			f.dialed = append(f.dialed, to)
			fail := f.failDial[to.Addr()]
			target := f.target
			if to, ok := f.targets[to.Addr()]; ok {
				target = to
			}
			f.mu.Unlock()
			if fail {
				return nil, errors.New("connection refused")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", target)
		},
		HostAddrs: func() ([]netip.Addr, error) { return []netip.Addr{hostAddr}, nil },
		Keys: func() (map[string]*ecdh.PrivateKey, []error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return maps.Clone(f.keys), f.keyErrs
		},
		ListenLLM: func(netip.Addr) (net.Listener, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				f.llmListeners = append(f.llmListeners, l)
			}
			return l, err
		},
		Now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.now.IsZero() {
				return time.Now()
			}
			return f.now
		},
		UsageTick: f.tick,
	})
	t.Cleanup(func() { _ = f.gw.Close() })
	return f
}

// echo answers each connection with what it reads.
func echo(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			_, _ = io.Copy(c, c)
		}()
	}
}

// table is a table whose one workspace is the tests' own connections, from loopback.
func table(hosts ...string) egressapi.Table {
	return egressapi.Table{
		Listen:     netip.MustParseAddr("10.88.0.1"),
		Forbidden:  []netip.Prefix{netip.MustParsePrefix("10.88.0.0/16")},
		Workspaces: []egressapi.Workspace{{ID: workspaceID, Source: loopback, Hosts: hosts}},
	}
}

// gatewayAddr returns the address of the listener the gateway opened last.
func (f *fixture) gatewayAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(f.t, f.listeners, "the gateway opened no listener")
	return f.listeners[len(f.listeners)-1].Addr().String()
}

// send writes raw to the gateway and returns its answer's status and reason, and the connection
// with what is left of it to read.
func (f *fixture) send(raw string) (*http.Response, net.Conn, *bufio.Reader) {
	c, err := net.Dial("tcp", f.gatewayAddr())
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = c.Close() })
	require.NoError(f.t, c.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(c, raw)
	require.NoError(f.t, err)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	require.NoError(f.t, err)
	return resp, c, br
}

func connectTo(target string, headers ...string) string {
	return "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n" + strings.Join(headers, "") + "\r\n"
}

func body(t *testing.T, resp *http.Response) string {
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// waitLine waits for the log line whose msg is msg and returns it.
func (f *fixture) waitLine(msg string) map[string]any {
	var found map[string]any
	require.Eventually(f.t, func() bool {
		for _, l := range f.log.lines(f.t) {
			if l["msg"] == msg {
				found = l
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "no %q line in the log:\n%s", msg, f.log)
	return found
}

func (f *fixture) dials() []netip.AddrPort {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]netip.AddrPort(nil), f.dialed...)
}

func TestGateway_CarriesAConnectToAnAllowedHostAndRecordsIt(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))

	resp, c, br := f.send(connectTo("api.example.com:443", "Proxy-Authorization: Basic c2VjcmV0LXZhbHVl\r\n"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err := io.WriteString(c, "ping")
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(br, got)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(got))
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	_, err = io.ReadAll(br)
	require.NoError(t, err)

	line := f.waitLine("egress tunnel")
	assert.Equal(t, workspaceID, line["workspace"])
	assert.Equal(t, "api.example.com", line["host"])
	assert.EqualValues(t, 443, line["port"])
	assert.Equal(t, http.MethodConnect, line["method"])
	assert.Equal(t, "carried", line["outcome"])
	assert.EqualValues(t, 4, line["bytesSent"])
	assert.EqualValues(t, 4, line["bytesReceived"])
	assert.Contains(t, line, "time")
	assert.NotContains(t, f.log.String(), "c2VjcmV0LXZhbHVl", "a header value reached the log")
	assert.Equal(t, []netip.AddrPort{netip.AddrPortFrom(publicAddr, 443)}, f.dials(), "the gateway dials the address it checked")
}

func TestGateway_CarriesAWildcardHostAndANamedPort(t *testing.T) {
	f := newFixture(t)
	f.names["a.b.example.com"] = []netip.Addr{publicAddr}
	f.names["git.example.org"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("*.example.com", "git.example.org:22")))

	resp, _, _ := f.send(connectTo("A.B.Example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "a name is matched without case")
	resp, _, _ = f.send(connectTo("git.example.org:22"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _, _ = f.send(connectTo("git.example.org:443"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a host that names a port reaches that port alone")
	resp, _, _ = f.send(connectTo("example.com:443"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a wildcard matches names below it, not its own")
}

func TestGateway_RefusesADestinationTheWorkspaceDoesNotName(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	f.names["other.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))

	resp, _, _ := f.send(connectTo("other.example.com:443"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, body(t, resp), "not one of the workspace's hosts")
	line := f.waitLine("egress refused")
	assert.Equal(t, workspaceID, line["workspace"])
	assert.Equal(t, "other.example.com", line["host"])
	assert.EqualValues(t, 443, line["port"])
	assert.Equal(t, "refused", line["outcome"])
	assert.Empty(t, f.dials(), "nothing is dialed for a refused destination")
	assert.Empty(t, f.resolves, "nothing is resolved for a refused destination")

	resp, _, _ = f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "control: the workspace's own host is carried")
}

func TestGateway_RefusesAConnectionFromASourceNoWorkspaceHolds(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	other := table("api.example.com")
	other.Workspaces[0].Source = netip.MustParseAddr("10.88.0.9")
	require.NoError(t, f.gw.SetTable(other))

	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, body(t, resp), "no workspace's")
	line := f.waitLine("egress refused")
	assert.Equal(t, "127.0.0.1", line["source"])
	assert.Equal(t, "", line["workspace"])
	assert.Empty(t, f.dials())

	require.NoError(t, f.gw.SetTable(table("api.example.com")))
	resp, _, _ = f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "control: the same request from a workspace's source is carried")
}

func TestGateway_RefusesAnHTTPURLToAPortTheWorkspaceDoesNotNameWithoutItsPathOrQueryInTheLog(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))

	resp, _, _ := f.send("GET http://api.example.com/private/path?token=query-secret HTTP/1.1\r\nHost: api.example.com\r\nAuthorization: Bearer header-secret\r\n\r\n")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "an http:// URL with no port is port 80, which the list's api.example.com (443) does not name")
	assert.Contains(t, body(t, resp), "not one of the workspace's hosts")
	line := f.waitLine("egress refused")
	assert.Equal(t, http.MethodGet, line["method"])
	assert.Equal(t, "api.example.com", line["host"])
	assert.Equal(t, workspaceID, line["workspace"])
	for _, s := range []string{"/private/path", "query-secret", "header-secret"} {
		assert.NotContains(t, f.log.String(), s)
	}
	assert.Empty(t, f.dials(), "nothing is forwarded")
}

func TestGateway_RefusesANameThatResolvesOnlyToForbiddenAddresses(t *testing.T) {
	tests := []struct {
		name string
		addr netip.Addr
	}{
		{"a Machine's address, inside a forbidden prefix", machineAddr},
		{"the host's own address", hostAddr},
		{"loopback", loopback},
		{"IPv6 loopback", netip.IPv6Loopback()},
		{"loopback mapped into IPv6", netip.MustParseAddr("::ffff:127.0.0.1")},
		{"link-local", netip.MustParseAddr("169.254.169.254")},
		{"IPv6 link-local", netip.MustParseAddr("fe80::1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.names["api.example.com"] = []netip.Addr{tt.addr}
			require.NoError(t, f.gw.SetTable(table("api.example.com")))

			resp, _, _ := f.send(connectTo("api.example.com:443"))
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			assert.Contains(t, body(t, resp), "may not reach")
			assert.Empty(t, f.dials(), "a forbidden address is never dialed")
		})
	}
}

func TestGateway_DialsOnlyTheAdmittedAddressesOfAName(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{machineAddr, publicAddr, loopback, publicAddr2}
	f.failDial[publicAddr] = true
	require.NoError(t, f.gw.SetTable(table("api.example.com")))

	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []netip.AddrPort{netip.AddrPortFrom(publicAddr, 443), netip.AddrPortFrom(publicAddr2, 443)}, f.dials(),
		"the forbidden addresses are skipped, and the next admitted one is tried when one does not answer")
	assert.Equal(t, []string{"api.example.com"}, f.resolves, "the name is resolved once")
}

func TestGateway_RefusesWhenNoAdmittedAddressAnswersOrTheNameDoesNotResolve(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	f.failDial[publicAddr] = true
	require.NoError(t, f.gw.SetTable(table("api.example.com", "missing.example.com")))

	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	resp, _, _ = f.send(connectTo("missing.example.com:443"))
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, body(t, resp), "did not resolve")
}

func TestGateway_HoldsNoListenerUntilItHasATable(t *testing.T) {
	f := newFixture(t)
	assert.Equal(t, egressapi.Health{}, f.gw.Health())

	bad := table("10.0.0.1")
	err := f.gw.SetTable(bad)
	require.ErrorIs(t, err, gateway.ErrInvalid)
	assert.Empty(t, f.listens, "a table that does not check opens no listener")
	assert.Equal(t, egressapi.Health{}, f.gw.Health())

	require.NoError(t, f.gw.SetTable(table("api.example.com")))
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("10.88.0.1")}, f.listens)
	h := f.gw.Health()
	assert.True(t, h.Table)
	assert.Equal(t, 1, h.Workspaces)
	assert.Equal(t, f.gatewayAddr(), h.Listen.String())
}

func TestGateway_KeepsItsTableWhenANewOneIsRefused(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))

	invalid := table("api.example.com")
	invalid.Workspaces = append(invalid.Workspaces, egressapi.Workspace{ID: workspaceID, Source: publicAddr})
	require.ErrorIs(t, f.gw.SetTable(invalid), gateway.ErrInvalid)

	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the previous table still carries")
}

func TestGateway_KeepsItsListenerWhenTheNewAddressCannotBeOpened(t *testing.T) {
	var opened []net.Listener
	gw := gateway.New(gateway.Config{
		Log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		ListenLLM: func(netip.Addr) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") },
		Listen: func(addr netip.Addr) (net.Listener, error) {
			if addr == netip.MustParseAddr("10.88.0.2") {
				return nil, errors.New("address not available")
			}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			opened = append(opened, l)
			return l, err
		},
	})
	t.Cleanup(func() { _ = gw.Close() })
	require.NoError(t, gw.SetTable(table("api.example.com")))

	moved := table("api.example.com", "other.example.com")
	moved.Listen = netip.MustParseAddr("10.88.0.2")
	err := gw.SetTable(moved)
	require.Error(t, err)
	assert.NotErrorIs(t, err, gateway.ErrInvalid)
	h := gw.Health()
	assert.Equal(t, opened[0].Addr().String(), h.Listen.String())
	c, err := net.Dial("tcp", opened[0].Addr().String())
	require.NoError(t, err, "the old listener is still open")
	_ = c.Close()
}

func TestGateway_MovesToANewListenAddress(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))
	first := f.gatewayAddr()

	moved := table("api.example.com")
	moved.Listen = netip.MustParseAddr("10.88.0.2")
	require.NoError(t, f.gw.SetTable(moved))
	assert.NotEqual(t, first, f.gatewayAddr())
	_, err := net.DialTimeout("tcp", first, time.Second)
	assert.Error(t, err, "the old listener is closed")
	resp, _, _ := f.send(connectTo("api.example.com:443"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	require.NoError(t, f.gw.SetTable(moved))
	assert.Len(t, f.listens, 2, "a table at the same address keeps the listener")
}

func TestGateway_RefusesATargetThatIsNotAHostAndPort(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.gw.SetTable(table("api.example.com")))
	for _, target := range []string{"api.example.com", "api.example.com:0", "api.example.com:https", ":443"} {
		resp, _, _ := f.send(connectTo(target))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, target)
	}
	assert.Empty(t, f.dials())
}

func TestGateway_CloseEndsATunnel(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com")))
	resp, _, br := f.send(connectTo("api.example.com:443"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	done := make(chan error, 1)
	go func() { done <- f.gw.Close() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end the tunnel")
	}
	_, err := br.ReadByte()
	assert.Error(t, err, "the workspace's side is closed")
}

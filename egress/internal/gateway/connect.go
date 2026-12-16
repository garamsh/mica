package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/egressapi"
)

const (
	// maxRequestHeader bounds the request line and headers the gateway reads before it answers.
	maxRequestHeader = 64 << 10
	// requestTimeout bounds how long the gateway waits for a request's line and headers.
	requestTimeout = 30 * time.Second
	// dialTimeout bounds each connection to a destination address.
	dialTimeout = 10 * time.Second
)

// record is what one log line of the gateway holds: never a header value, a path or a query, since
// a workspace's request may carry credentials of its own there (ADR 0081 item 8).
type record struct {
	source netip.Addr
	// socket is the path of the workspace's socket the connection came in on, in place of source.
	socket    string
	workspace string
	method    string
	host      string
	port      uint16
}

func (r record) attrs() []any {
	a := []any{"source", r.source.String()}
	if r.socket != "" {
		a = []any{"socket", r.socket}
	}
	a = append(a, "workspace", r.workspace, "method", r.method, "host", r.host)
	if r.port != 0 {
		a = append(a, "port", r.port)
	}
	return a
}

// refusal is an answer the gateway gives instead of a tunnel: its status and the reason, which the
// workspace reads and the log records.
type refusal struct {
	status int
	reason string
}

func (g *Gateway) refuse(c io.Writer, rec record, r refusal) {
	g.conf.Log.Warn("egress refused", append(rec.attrs(), "outcome", "refused", "status", r.status, "reason", r.reason)...)
	body := r.reason + "\n"
	_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		r.status, http.StatusText(r.status), len(body), body)
}

// serve answers one connection: one request, and for a CONNECT it carries, the tunnel after it.
// The connection's workspace is the one of the socket tag names, or when tag is nil the one of its
// source address.
func (g *Gateway) serve(c net.Conn, tag *socketTag) {
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(g.ctx, func() { _ = c.Close() })
	defer stop()

	rec := record{}
	if tag != nil {
		rec.socket = tag.path
	} else {
		rec.source = addrOf(c.RemoteAddr())
	}
	_ = c.SetReadDeadline(time.Now().Add(requestTimeout))
	limited := &io.LimitedReader{R: c, N: maxRequestHeader}
	br := bufio.NewReader(limited)
	req, err := http.ReadRequest(br)
	if err != nil {
		g.refuse(c, rec, refusal{http.StatusBadRequest, "the request could not be read as HTTP"})
		return
	}
	rec.method = req.Method

	st := g.state.Load()
	if st == nil {
		g.refuse(c, rec, refusal{http.StatusServiceUnavailable, "the gateway holds no table"})
		return
	}
	ws, reason, ok := st.workspaceOf(rec.source, tag)
	if !ok {
		rec.host = hostOf(req)
		g.refuse(c, rec, refusal{http.StatusForbidden, reason})
		return
	}
	rec.workspace = ws.ID
	if req.Method != http.MethodConnect {
		g.forward(c, req, limited, st, ws, rec)
		return
	}
	host, port, ok := splitAuthority(req.RequestURI)
	rec.host, rec.port = host, port
	if !ok {
		g.refuse(c, rec, refusal{http.StatusBadRequest, "the CONNECT target is not a host and a port"})
		return
	}
	if !ws.Permits(host, port) {
		g.refuse(c, rec, refusal{http.StatusForbidden, "the destination is not one of the workspace's hosts"})
		return
	}
	up, r := g.connect(host, port, &st.Rules)
	if up == nil {
		g.refuse(c, rec, r)
		return
	}
	defer func() { _ = up.Close() }()
	stopUp := context.AfterFunc(g.ctx, func() { _ = up.Close() })
	defer stopUp()

	_ = c.SetReadDeadline(time.Time{})
	limited.N = math.MaxInt64
	if a := st.authorities[ws.ID]; a != nil && a.Covers(host, port) {
		g.intercept(&bufferedConn{Conn: c, r: br}, up, ws, a, rec)
		return
	}
	if _, err := io.WriteString(c, established); err != nil {
		return
	}
	sent, received := tunnel(c, br, up)
	g.conf.Log.Info("egress tunnel", append(rec.attrs(), "outcome", "carried", "bytesSent", sent, "bytesReceived", received)...)
}

// forward carries one request in absolute form, http://, which req is, to its host (ADR 0081 item
// 5). To a host a secret the workspace binds is allowed for, it goes over TLS that verifies the
// host's certificate, with the secrets put in, so the workspace needs no CA (item 13); to another
// of the workspace's hosts, as plain HTTP with nothing put in. A URL that names no port is the
// entry of port 443 when a bound secret is allowed for it, and of port 80 otherwise
// (docs/architecture/naru/egress.md). limited bounds what is read of c until the request is taken.
func (g *Gateway) forward(c net.Conn, req *http.Request, limited *io.LimitedReader, st *state, ws egressapi.Allowed, rec record) {
	rec.host = hostOf(req)
	if req.URL == nil || req.URL.Scheme != "http" || req.URL.Host == "" {
		g.refuse(c, rec, refusal{http.StatusBadRequest, "a request other than CONNECT names an http:// URL in absolute form"})
		return
	}
	to, ok := route(req.URL, ws)
	rec.port = to.port
	if !ok {
		g.refuse(c, rec, refusal{http.StatusForbidden, "the destination is not one of the workspace's hosts"})
		return
	}
	up, r := g.connect(to.host, to.port, &st.Rules)
	if up == nil {
		g.refuse(c, rec, r)
		return
	}
	defer func() { _ = up.Close() }()
	stopUp := context.AfterFunc(g.ctx, func() { _ = up.Close() })
	defer stopUp()
	if to.verified {
		upTLS, r := g.upstreamTLS(up, to.host)
		if upTLS == nil {
			g.refuse(c, rec, r)
			return
		}
		up = upTLS
	}
	_ = c.SetReadDeadline(time.Time{})
	limited.N = math.MaxInt64
	g.relay(c, req, up, ws, to, rec)
}

// route returns where an http:// URL goes for the workspace ws, and false when ws may not reach it.
func route(u *url.URL, ws egressapi.Allowed) (destination, bool) {
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return destination{host: host}, false
		}
		port := uint16(n)
		return destination{host, port, ws.Intercepts(host, port)}, ws.Permits(host, port)
	}
	if ws.Intercepts(host, 443) {
		return destination{host, 443, true}, true
	}
	return destination{host, 80, false}, ws.Permits(host, 80)
}

// established is the answer to a CONNECT the gateway carries.
const established = "HTTP/1.1 200 Connection established\r\n\r\n"

// connect resolves host once, and connects to the first of its addresses that the check admits,
// trying the next admitted one when a connection fails. It returns nil and the refusal when no
// admitted address answers or none is admitted.
func (g *Gateway) connect(host string, port uint16, rules *egressapi.Rules) (net.Conn, refusal) {
	ctx, cancel := context.WithTimeout(g.ctx, requestTimeout)
	defer cancel()
	addrs, err := g.conf.Resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, refusal{http.StatusBadGateway, "the destination did not resolve"}
	}
	own, err := g.conf.HostAddrs()
	if err != nil {
		return nil, refusal{http.StatusServiceUnavailable, "the host's own addresses could not be read"}
	}
	r := refusal{http.StatusForbidden, "the destination resolves only to addresses a workspace may not reach"}
	for _, a := range addrs {
		if CheckAddress(a, own, rules.Forbidden()) != nil {
			continue
		}
		dctx, dcancel := context.WithTimeout(ctx, dialTimeout)
		up, err := g.conf.Dial(dctx, netip.AddrPortFrom(a.Unmap(), port))
		dcancel()
		if err == nil {
			return up, refusal{}
		}
		r = refusal{http.StatusBadGateway, "the destination did not answer"}
	}
	return nil, r
}

// tunnel copies bytes both ways until each side has ended, and returns how many went to the
// destination and how many came back. from reads the workspace's side, with what it sent after its
// request already buffered.
func tunnel(c net.Conn, from io.Reader, up net.Conn) (sent, received int64) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		sent, _ = io.Copy(up, from)
		closeWrite(up)
	}()
	received, _ = io.Copy(c, up)
	closeWrite(c)
	<-done
	return sent, received
}

// closeWrite ends c's sending side where c can, so the peer reads the end while its own side goes
// on, and closes c where it cannot.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// splitAuthority takes a CONNECT target, host:port, and returns the host lowercased and the
// port, which a CONNECT target always names.
func splitAuthority(target string) (string, uint16, bool) {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" {
		return "", 0, false
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return "", 0, false
	}
	return strings.ToLower(host), uint16(p), true
}

// hostOf returns the host a request that is refused named, for its record: the URL's host in
// absolute form, else the Host header's, without its port. Never the path or the query.
func hostOf(req *http.Request) string {
	h := req.Host
	if req.URL != nil && req.URL.Host != "" {
		h = req.URL.Host
	}
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	return strings.ToLower(h)
}

// addrOf returns the IP address of a connection's peer, unmapped from IPv6, or the zero Addr when
// it has none.
func addrOf(a net.Addr) netip.Addr {
	if t, ok := a.(*net.TCPAddr); ok {
		ip, _ := netip.AddrFromSlice(t.IP)
		return ip.Unmap()
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

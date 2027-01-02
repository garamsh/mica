package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coder/websocket"

	"github.com/garamsh/mica/lib/computerapi"
)

// Accept upgrades a request for one of a session's connections: to a WebSocket, or to the plain
// framing for a request that came on a Unix socket and asks for it. It answers a request it does not
// upgrade itself, with status 400 or 426, and with 403 one OriginAllowed refuses.
func Accept(w http.ResponseWriter, r *http.Request, limit int, origins ...string) (*Conn, error) {
	if !OriginAllowed(r, origins) {
		http.Error(w, "the origin is not allowed", http.StatusForbidden)
		return nil, errors.New("the request came from a browser's page of an origin that is not allowed")
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), computerapi.SessionProtocol) {
		return acceptUnix(w, r, limit)
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{computerapi.SessionProtocol},
		// The library lets in a page of the computer's own host; OriginAllowed, above, does not.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil, fmt.Errorf("accept the WebSocket: %w", err)
	}
	if ws.Subprotocol() != computerapi.SessionProtocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "the subprotocol is "+computerapi.SessionProtocol)
		return nil, errors.New("the WebSocket names another subprotocol")
	}
	ws.SetReadLimit(int64(limit))
	return &Conn{ws: ws, max: limit}, nil
}

// OnSocket answers whether r came on a Unix socket, so from a client on the computer's host.
func OnSocket(r *http.Request) bool {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return local != nil && local.Network() == "unix"
}

// Upgradable answers whether r asks for an upgrade Accept takes, its origin aside, so that a server
// does what an upgrade costs only for one.
func Upgradable(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), computerapi.SessionProtocol) {
		return OnSocket(r) && r.ProtoMajor == 1
	}
	keys := r.Header.Values("Sec-WebSocket-Key")
	if !r.ProtoAtLeast(1, 1) || !hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || len(keys) != 1 {
		return false
	}
	if key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keys[0])); err != nil || len(key) != 16 {
		return false
	}
	// The first protocol offered that is this one in any case is what the answer names.
	for _, offered := range tokens(r.Header, "Sec-WebSocket-Protocol") {
		if strings.EqualFold(offered, computerapi.SessionProtocol) {
			return offered == computerapi.SessionProtocol
		}
	}
	return false
}

func tokens(h http.Header, name string) []string {
	var all []string
	for _, value := range h.Values(name) {
		for t := range strings.SplitSeq(value, ",") {
			all = append(all, strings.TrimSpace(t))
		}
	}
	return all
}

func hasToken(h http.Header, name, token string) bool {
	return slices.ContainsFunc(tokens(h, name), func(t string) bool { return strings.EqualFold(t, token) })
}

// OriginAllowed answers whether r may be upgraded: it names no origin, as no program but a browser
// does, or one of origins, such as "https://screen.example.com".
func OriginAllowed(r *http.Request, origins []string) bool {
	given := r.Header.Values("Origin")
	return len(given) == 0 || (len(given) == 1 && slices.Contains(origins, given[0]))
}

func acceptUnix(w http.ResponseWriter, r *http.Request, limit int) (*Conn, error) {
	refuse := func(why string) (*Conn, error) {
		http.Error(w, why, http.StatusBadRequest)
		return nil, errors.New(why)
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if local == nil || local.Network() != "unix" {
		return refuse("the upgrade to " + computerapi.SessionProtocol + " is served on a Unix socket only")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok || r.ProtoMajor != 1 {
		return refuse("the upgrade needs HTTP/1.1")
	}
	raw, buf, err := hijacker.Hijack()
	if err != nil {
		return nil, fmt.Errorf("take the connection: %w", err)
	}
	early, _ := buf.Reader.Peek(buf.Reader.Buffered())
	c := &Conn{raw: raw, max: limit, early: bytes.NewReader(bytes.Clone(early))}
	_, err = io.WriteString(raw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+computerapi.SessionProtocol+"\r\n\r\n")
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("answer the upgrade: %w", err)
	}
	return c, nil
}

// Endpoint is where a computer is reached.
type Endpoint struct {
	// URL is the computer's: https, or http with Socket.
	URL string
	// Socket is the path of the Unix socket the computer is served on, if it is.
	Socket string
	// TLS verifies the server and may hold the client's certificate.
	TLS *tls.Config
}

// Path answers the URL of a path below the computer's.
func (e Endpoint) Path(path string) string {
	return strings.TrimRight(e.URL, "/") + "/" + path
}

func (e Endpoint) dialSocket(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", e.Socket)
}

// Transport answers a transport for the calls that are no upgrade, over HTTP/2.
func (e Endpoint) Transport() *http.Transport {
	t := &http.Transport{Protocols: new(http.Protocols)}
	if e.Socket != "" {
		t.Protocols.SetUnencryptedHTTP2(true)
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return e.dialSocket(ctx) }
		return t
	}
	t.Protocols.SetHTTP2(true)
	t.TLSClientConfig = e.TLS.Clone()
	return t
}

// RefusedError is a computer's answer to an upgrade it refused.
type RefusedError struct {
	Status int
	// Problem is the body, an RFC 9457 problem from a computer that keeps the contract.
	Problem []byte
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("the computer answered %d: %s", e.Status, e.Problem)
}

// maxProblem is the most that is read of a refusal's body.
const maxProblem = 64 << 10

// Dial opens one of a session's connections, computerapi.PathControl or computerapi.PathMedia, in
// the binding of the endpoint. header carries the credential.
func (e Endpoint) Dial(ctx context.Context, path string, header http.Header, limit int) (*Conn, error) {
	if e.Socket != "" {
		return e.dialUnix(ctx, path, header, limit)
	}
	t := &http.Transport{Protocols: new(http.Protocols), TLSClientConfig: e.TLS.Clone()}
	t.Protocols.SetHTTP1(true)
	ws, resp, err := websocket.Dial(ctx, e.Path(path), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: t}, HTTPHeader: header, Subprotocols: []string{computerapi.SessionProtocol},
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, refused(resp)
		}
		return nil, fmt.Errorf("dial the computer: %w", err)
	}
	ws.SetReadLimit(int64(limit))
	return &Conn{ws: ws, max: limit}, nil
}

func (e Endpoint) dialUnix(ctx context.Context, path string, header http.Header, limit int) (*Conn, error) {
	u, err := url.Parse(e.Path(path))
	if err != nil {
		return nil, fmt.Errorf("the computer's URL: %w", err)
	}
	raw, err := e.dialSocket(ctx)
	if err != nil {
		return nil, fmt.Errorf("dial the computer: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	req := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: header.Clone()}
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", computerapi.SessionProtocol)
	if err := req.Write(raw); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("ask for the upgrade: %w", err)
	}
	// No descriptor comes before the client's first message, so none is lost to this buffer.
	buf := bufio.NewReader(raw)
	resp, err := http.ReadResponse(buf, req)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("read the answer to the upgrade: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer raw.Close()
		return nil, refused(resp)
	}
	early, _ := buf.Peek(buf.Buffered())
	return &Conn{raw: raw, max: limit, early: bytes.NewReader(bytes.Clone(early)), takesFiles: true}, nil
}

func refused(resp *http.Response) error {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProblem))
	return &RefusedError{Status: resp.StatusCode, Problem: body}
}

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mvmd/egress/internal/provider"
	"github.com/garamsh/mvmd/lib/egressapi"
)

const (
	// maxBody bounds a body the gateway reads to put a secret in: a larger one is refused rather
	// than carried with its placeholders in it (docs/architecture/naru/egress.md).
	maxBody = 1 << 20
	// maxResponseHeader bounds the status lines and headers of the answers to one request the
	// gateway reads, to find the final status it records.
	maxResponseHeader = 1 << 20
)

// hopByHop are the headers that concern one connection and not the request, which a proxy does not
// carry on (RFC 9110 §7.6.1), with the ones a request names in its Connection header.
var hopByHop = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authorization", "Proxy-Authenticate", "TE", "Upgrade"}

// destination is where the gateway sends one request: the host and port it checked, and whether
// the connection is TLS that verified the host's certificate.
type destination struct {
	host     string
	port     uint16
	verified bool
}

// relay carries req to up and the answer back to w, unchanged, putting in each secret the
// workspace binds where it may be put (ADR 0081 item 7, ADR 0083 item 5). It refuses req instead,
// and forwards none of it, when req carries a bound placeholder that cannot be put in, and records
// the request either way.
func (g *Gateway) relay(w io.Writer, req *http.Request, up net.Conn, ws egressapi.Allowed, to destination, rec record) {
	put, r := prepare(w, req, ws.Bindings, to, g.value)
	if r.status != 0 {
		g.refuse(w, rec, r)
		return
	}
	req.Close = true // one request a connection upstream, so the answer ends where the connection does
	go func() { _ = req.Write(up) }()
	status, answered, err := relayAnswer(w, bufio.NewReaderSize(up, 64<<10))
	if !answered {
		g.refuse(w, rec, refusal{http.StatusBadGateway, "the destination did not answer the request"})
		return
	}
	for _, name := range put {
		g.records.use(use{ws.ID, secretOf(ws.Bindings, name)}, to.host, g.conf.Now())
	}
	attrs := append(rec.attrs(), "outcome", "forwarded", "status", status, "secrets", put)
	if err != nil {
		g.conf.Log.Warn("egress request", append(attrs, "reason", "the answer ended early")...)
		return
	}
	g.conf.Log.Info("egress request", attrs...)
}

// prepare puts in req each secret of bs it may, and returns the secrets it put in, by name, or the
// refusal of req. It searches req's header names and values, its path and its query, and its body
// when it reads it, which it does only when a secret that may be put in the body applies to to.
// A placeholder found anywhere whose secret is not allowed for to, or with no verified TLS to it,
// refuses req. One whose secret applies is put in the header values, and in the query and the body
// only for a secret that turned them on; the path is never changed. value gives what is put in
// for a secret, or the refusal when it cannot be had. w takes the interim answer to a request that
// waits for one before it sends its body, when prepare reads the body.
func prepare(w io.Writer, req *http.Request, bs []egressapi.Bound, to destination, value func(egressapi.Bound) (string, refusal)) ([]string, refusal) {
	if req.Header.Get("Upgrade") != "" {
		return nil, refusal{http.StatusNotImplemented, "the gateway does not carry a request to change protocol"}
	}
	for _, f := range req.Header.Values("Connection") {
		for name := range strings.SplitSeq(f, ",") {
			req.Header.Del(strings.TrimSpace(name))
		}
	}
	for _, h := range hopByHop {
		req.Header.Del(h)
	}
	path := rawPath(req.RequestURI)
	if len(bs) == 0 {
		keep(req, path)
		return nil, refusal{}
	}
	if len(req.Trailer) != 0 {
		return nil, refusal{http.StatusNotImplemented, "the gateway does not carry a request with trailers from a workspace that binds a secret"}
	}

	applies := func(b egressapi.Bound) bool { return to.verified && b.Allows(to.host, to.port) }
	var body []byte
	readBody := false
	for _, b := range bs {
		readBody = readBody || b.Body && applies(b)
	}
	if readBody && req.Body != nil && req.Body != http.NoBody {
		if enc := req.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
			return nil, refusal{http.StatusUnsupportedMediaType, "the gateway does not put a secret in a body with a Content-Encoding"}
		}
		if strings.EqualFold(req.Header.Get("Expect"), "100-continue") {
			req.Header.Del("Expect")
			if _, err := io.WriteString(w, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				return nil, refusal{http.StatusBadRequest, "the request's body could not be read"}
			}
		}
		var err error
		body, err = io.ReadAll(io.LimitReader(req.Body, maxBody+1))
		switch {
		case err != nil:
			return nil, refusal{http.StatusBadRequest, "the request's body could not be read"}
		case len(body) > maxBody:
			return nil, refusal{http.StatusRequestEntityTooLarge, fmt.Sprintf("the gateway puts a secret in a body of at most %d bytes", maxBody)}
		}
	}

	var headers, query, inBody []string
	var put []string
	for _, b := range bs {
		inHeader := headerHolds(req.Header, b.Placeholder)
		inQuery := strings.Contains(req.URL.RawQuery, b.Placeholder)
		found := inHeader || inQuery || strings.Contains(path, b.Placeholder) || bytes.Contains(body, []byte(b.Placeholder))
		switch {
		case !found:
			continue
		case !b.Allows(to.host, to.port):
			return nil, refusal{http.StatusForbidden, "the request carries a placeholder whose secret is not allowed for its host"}
		case !to.verified:
			return nil, refusal{http.StatusForbidden, "the request carries a placeholder with no verified TLS to its host"}
		}
		needs := inHeader || b.Query && inQuery || b.Body && bytes.Contains(body, []byte(b.Placeholder))
		if !needs {
			continue
		}
		v, r := value(b)
		if r.status != 0 {
			return nil, r
		}
		headers = append(headers, b.Placeholder, v)
		if b.Query {
			query = append(query, b.Placeholder, url.QueryEscape(v))
		}
		if b.Body {
			inBody = append(inBody, b.Placeholder, v)
		}
		if !slices.Contains(put, b.Secret.String()) {
			put = append(put, b.Secret.String())
		}
	}

	if len(headers) != 0 {
		rep := strings.NewReplacer(headers...)
		for name, vs := range req.Header {
			for i, v := range vs {
				vs[i] = rep.Replace(v)
			}
			req.Header[name] = vs
		}
	}
	if len(query) != 0 {
		req.URL.RawQuery = strings.NewReplacer(query...).Replace(req.URL.RawQuery)
	}
	if body != nil {
		if len(inBody) != 0 {
			body = []byte(strings.NewReplacer(inBody...).Replace(string(body)))
		}
		req.Body, req.ContentLength, req.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		req.Header.Del("Content-Length")
	}
	keep(req, path)
	return put, refusal{}
}

// headerHolds reports whether a header name or value of h holds p.
func headerHolds(h http.Header, p string) bool {
	for name, vs := range h {
		if strings.Contains(name, p) {
			return true
		}
		for _, v := range vs {
			if strings.Contains(v, p) {
				return true
			}
		}
	}
	return false
}

// keep makes req write its path as the workspace sent it, and no User-Agent it did not send, so
// the gateway changes nothing in a request but what it puts in and the headers of one connection.
func keep(req *http.Request, path string) {
	if !strings.HasPrefix(path, "//") {
		req.URL.Opaque = path
	}
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header["User-Agent"] = []string{""}
	}
}

// rawPath returns the path of a request target as it was sent: an origin form's up to its query,
// an absolute form's after its authority, "/" when it names none, and "*" as it is.
func rawPath(target string) string {
	if target == "*" {
		return target
	}
	if !strings.HasPrefix(target, "/") {
		if _, rest, ok := strings.Cut(target, "://"); ok {
			target = rest
		}
		i := strings.IndexAny(target, "/?")
		if i < 0 {
			return "/"
		}
		target = target[i:]
	}
	p, _, _ := strings.Cut(target, "?")
	if p == "" {
		return "/"
	}
	return p
}

// relayAnswer copies the answers to one request from up to w unchanged, and returns the status of
// the final one, whether any byte of an answer reached w, and an error when the answers could not
// be read whole. Interim answers (1xx but 101) are copied and passed over.
func relayAnswer(w io.Writer, up *bufio.Reader) (status int, answered bool, err error) {
	read := 0
	for {
		line, err := up.ReadSlice('\n')
		if err != nil {
			return 0, false, err
		}
		_, code, ok := strings.Cut(string(line), " ")
		if !ok || len(code) < 3 {
			return 0, false, errors.New("the answer's status line is not HTTP")
		}
		status, err = strconv.Atoi(code[:3])
		if err != nil {
			return 0, false, errors.New("the answer's status line is not HTTP")
		}
		answered = true
		if _, err := w.Write(line); err != nil {
			return status, true, err
		}
		for {
			line, err := up.ReadSlice('\n')
			if err != nil {
				return status, true, err
			}
			if read += len(line); read > maxResponseHeader {
				return status, true, errors.New("the answer's headers are too long")
			}
			if _, err := w.Write(line); err != nil {
				return status, true, err
			}
			if len(bytes.TrimRight(line, "\r\n")) == 0 {
				break
			}
		}
		if status >= 200 || status == http.StatusSwitchingProtocols {
			break
		}
	}
	_, err = io.Copy(w, up)
	return status, true, err
}

// value returns what is put in for b: its value for a fixed secret, and a token obtained with it
// for a secret whose provider issues one (ADR 0083 item 4). It refuses with 503 a secret whose
// value the gateway lacks (ADR 0081 item 9), naming it and why, as a seal that does not open (ADR
// 0104 item 6), and with 502 one whose token cannot be obtained, naming the secret and the
// provider's reason, never the key, the JWT or a token.
func (g *Gateway) value(b egressapi.Bound) (string, refusal) {
	if b.Value == "" {
		return "", refusal{http.StatusServiceUnavailable, "the gateway lacks the value of the secret " + b.Secret.String() + ", which the request needs: " + b.Lacks}
	}
	if b.GitHubApp == nil && b.OAuth == nil {
		return string(b.Value), refusal{}
	}
	ctx, cancel := context.WithTimeout(g.ctx, requestTimeout)
	defer cancel()
	token, err := g.tokens.Token(ctx, b, time.Now())
	if err != nil {
		reason := "the provider failed"
		if e, ok := errors.AsType[*provider.Error](err); ok {
			reason = e.Reason
		}
		return "", refusal{http.StatusBadGateway, "the gateway could not obtain a token for " + b.Secret.String() + ": " + reason}
	}
	return token, refusal{}
}

// secretOf returns the secret of bs that name, a SecretRef's String, names.
func secretOf(bs []egressapi.Bound, name string) egressapi.SecretRef {
	for _, b := range bs {
		if b.Secret.String() == name {
			return b.Secret
		}
	}
	return egressapi.SecretRef{}
}

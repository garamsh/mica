package gateway_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// marker begins every secret value the tests put in the table, so each test can search the whole
// log for it.
const marker = "egress-test-secret-value-"

// value is the github secret's value. Its space and ampersand are escaped in a query and kept as
// they are in a header value and a body.
const value = marker + "a b&c"

var other = egressapi.SecretRef{Caller: "alice", Name: "other"}

// secret is a secret as the tests write it: its value, and an OAuthRefresh's client secret, in
// plaintext, which secretTable seals to a key as a caller would (ADR 0104).
type secret struct {
	Value     string
	Body      bool
	Query     bool
	Provider  string
	GitHubApp *egressapi.GitHubApp
	OAuth     *egressapi.OAuthRefresh
	LLM       *egressapi.LLM
	// Key is the key the value is sealed to: gatewayKey when nil.
	Key *ecdh.PrivateKey
}

// seal returns the table's form of s for ref and hosts: its value, and its client secret, sealed
// to its key with the secret's own fields. A secret without a value has none in the table.
func (s secret) seal(ref egressapi.SecretRef, hosts ...string) egressapi.Secret {
	out := egressapi.Secret{SecretRef: ref, Hosts: hosts, Body: s.Body, Query: s.Query, Provider: s.Provider, GitHubApp: s.GitHubApp, LLM: s.LLM}
	if s.OAuth != nil {
		o := *s.OAuth
		o.ClientSecret = ""
		out.OAuth = &o
	}
	if s.Value == "" {
		return out
	}
	k := s.Key
	if k == nil {
		k = gatewayKey
	}
	pub := k.PublicKey().Bytes()
	out.KeyID = sealed.KeyID(pub)
	info, err := out.Fields().Info(sealed.ValueLabel)
	if err != nil {
		panic(err)
	}
	if out.Sealed, err = sealed.Seal(pub, info, []byte(s.Value)); err != nil {
		panic(err)
	}
	if s.OAuth != nil && s.OAuth.ClientSecret != "" {
		if info, err = out.Fields().Info(sealed.ClientSecretLabel); err != nil {
			panic(err)
		}
		if out.OAuth.SealedClientSecret, err = sealed.Seal(pub, info, []byte(s.OAuth.ClientSecret)); err != nil {
			panic(err)
		}
	}
	return out
}

// secretTable is a table whose workspace may reach hosts and binds GH_TOKEN to the github secret,
// allowed for api.github.com, with its value sealed and the opt-ins set, and OTHER_TOKEN to a
// secret allowed for other.example.com only.
func secretTable(hosts []string, gh secret) egressapi.Table {
	t := table(hosts...)
	t.Workspaces[0].Bindings = []egressapi.Binding{
		{Placeholder: "GH_TOKEN", Secret: github},
		{Placeholder: "OTHER_TOKEN", Secret: other},
	}
	t.Secrets = []egressapi.Secret{gh.seal(github, "api.github.com"), secret{Value: marker + "other"}.seal(other, "other.example.com")}
	return t
}

// echoed is what the echo destination received of one request.
type echoed struct {
	URI              string
	Host             string
	Header           http.Header
	Body             string
	ContentLength    int64
	TransferEncoding []string
}

// echoHandler answers each request with what it received of it, as an echoed, and counts them.
func echoHandler(hits *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(echoed{URI: r.RequestURI, Host: r.Host, Header: r.Header, Body: string(b),
			ContentLength: r.ContentLength, TransferEncoding: r.TransferEncoding})
	})
}

// serveEchoTLS starts an echo destination over TLS whose certificate the issuer signs for name,
// and points the fixture's dialer at it.
func (f *fixture) serveEchoTLS(is issuer, name string) *atomic.Int32 {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(f.t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, is.cert, &key.PublicKey, is.key)
	require.NoError(f.t, err)
	hits := &atomic.Int32{}
	srv := httptest.NewUnstartedServer(echoHandler(hits))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	f.t.Cleanup(srv.Close)
	f.mu.Lock()
	f.target = srv.Listener.Addr().String()
	f.mu.Unlock()
	return hits
}

// serveEchoPlain starts an echo destination over plain HTTP and points the fixture's dialer at it.
func (f *fixture) serveEchoPlain() *atomic.Int32 {
	hits := &atomic.Int32{}
	srv := httptest.NewServer(echoHandler(hits))
	f.t.Cleanup(srv.Close)
	f.mu.Lock()
	f.target = srv.Listener.Addr().String()
	f.mu.Unlock()
	return hits
}

// secretFixture is a fixture whose workspace binds the secrets of secretTable, reaching
// api.github.com through an echo destination over TLS the gateway trusts. Its log is searched for
// the marker when the test ends.
func secretFixture(t *testing.T, hosts []string, gh secret) (*fixture, *atomic.Int32) {
	f := newFixture(t)
	is := newIssuer(t)
	f.roots.AddCert(is.cert)
	f.names["api.github.com"] = []netip.Addr{publicAddr}
	hits := f.serveEchoTLS(is, "api.github.com")
	require.NoError(t, f.gw.SetTable(secretTable(hosts, gh)))
	t.Cleanup(func() {
		for i, l := range strings.Split(f.log.String(), "\n") {
			assert.NotContains(t, l, marker, "log line %d holds a secret's value", i)
		}
	})
	return f, hits
}

// do sends req through cl and returns the status and the echoed request, which is empty when the
// gateway answered instead of the destination.
func do(t *testing.T, cl *http.Client, req *http.Request) (int, echoed, string) {
	resp, err := cl.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var e echoed
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(b, &e), "%s", b)
	}
	return resp.StatusCode, e, string(b)
}

func newRequest(t *testing.T, method, target, body string, header ...string) *http.Request {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, target, r)
	require.NoError(t, err)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return req
}

func TestGateway_PutsABoundSecretInHeaderValuesOnlyByDefault(t *testing.T) {
	f, hits := secretFixture(t, []string{"api.github.com"}, secret{Value: value})

	req := newRequest(t, http.MethodPost, "https://api.github.com/repos/GH_TOKEN?token=GH_TOKEN", "{\"token\":\"GH_TOKEN\"}",
		"Authorization", "Bearer GH_TOKEN", "X-Both", "GH_TOKEN:GH_TOKEN")
	status, got, _ := do(t, f.client(), req)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+value, got.Header.Get("Authorization"))
	assert.Equal(t, value+":"+value, got.Header.Get("X-Both"), "each exact occurrence is put in")
	assert.Equal(t, "/repos/GH_TOKEN?token=GH_TOKEN", got.URI, "the path is never changed, and the query only for a secret that opts in")
	assert.Equal(t, "{\"token\":\"GH_TOKEN\"}", got.Body, "the body only for a secret that opts in")
	assert.EqualValues(t, 1, hits.Load())

	line := f.waitLine("egress request")
	assert.Equal(t, "forwarded", line["outcome"])
	assert.Equal(t, http.MethodPost, line["method"])
	assert.Equal(t, "api.github.com", line["host"])
	assert.EqualValues(t, 443, line["port"])
	assert.EqualValues(t, http.StatusOK, line["status"])
	assert.Equal(t, []any{"alice/github"}, line["secrets"])
	assert.NotContains(t, f.log.String(), "/repos", "no path in the log")
	assert.NotContains(t, f.log.String(), "token=", "no query in the log")
}

func TestGateway_PutsASecretInTheQueryAndTheBodyOnlyWhenItOptsIn(t *testing.T) {
	t.Run("query", func(t *testing.T) {
		f, _ := secretFixture(t, []string{"api.github.com"}, secret{Value: value, Query: true})
		status, got, _ := do(t, f.client(), newRequest(t, http.MethodPost, "https://api.github.com/x?a=GH_TOKEN&b=1", "GH_TOKEN"))
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, "/x?a="+url.QueryEscape(value)+"&b=1", got.URI, "put in the query, escaped as a query component")
		assert.Equal(t, "GH_TOKEN", got.Body, "not in the body, which the secret did not turn on")
	})
	t.Run("body of a known length", func(t *testing.T) {
		f, _ := secretFixture(t, []string{"api.github.com"}, secret{Value: value, Body: true})
		status, got, _ := do(t, f.client(), newRequest(t, http.MethodPost, "https://api.github.com/x?a=GH_TOKEN", "k=GH_TOKEN"))
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, "k="+value, got.Body)
		assert.EqualValues(t, len("k="+value), got.ContentLength, "the Content-Length is the rewritten body's")
		assert.Equal(t, "/x?a=GH_TOKEN", got.URI, "not in the query, which the secret did not turn on")
	})
	t.Run("chunked body", func(t *testing.T) {
		f, _ := secretFixture(t, []string{"api.github.com"}, secret{Value: value, Body: true})
		req := newRequest(t, http.MethodPost, "https://api.github.com/x", "")
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader("GH_TOKEN GH_TOKEN")), -1
		status, got, _ := do(t, f.client(), req)
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, value+" "+value, got.Body)
		assert.EqualValues(t, len(value)*2+1, got.ContentLength, "a chunked body goes on with its length")
		assert.Empty(t, got.TransferEncoding)
	})
}

func TestGateway_RefusesARequestItCannotPutABoundSecretIn(t *testing.T) {
	big := strings.Repeat("x", 1<<20) + "GH_TOKEN" // past the 1 MiB bound egress.md states
	tests := []struct {
		name    string
		secret  secret
		hosts   []string
		request func(t *testing.T) *http.Request
		control func(t *testing.T) *http.Request
		status  int
		reason  string
	}{
		{
			name: "a placeholder whose secret is not allowed for the host", secret: secret{Value: value},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer OTHER_TOKEN")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
			},
			status: http.StatusForbidden, reason: "the request carries a placeholder whose secret is not allowed for its host",
		},
		{
			name: "such a placeholder in the path", secret: secret{Value: value},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/OTHER_TOKEN", "")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/OTHER", "")
			},
			status: http.StatusForbidden, reason: "the request carries a placeholder whose secret is not allowed for its host",
		},
		{
			name: "such a placeholder in the query", secret: secret{Value: value},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x?t=OTHER_TOKEN", "")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x?t=OTHER", "")
			},
			status: http.StatusForbidden, reason: "the request carries a placeholder whose secret is not allowed for its host",
		},
		{
			name: "such a placeholder in a body the gateway reads", secret: secret{Value: value, Body: true},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", "OTHER_TOKEN")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", "OTHER")
			},
			status: http.StatusForbidden, reason: "the request carries a placeholder whose secret is not allowed for its host",
		},
		{
			name: "a secret whose value the gateway lacks", secret: secret{},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
			},
			control: func(t *testing.T) *http.Request { return newRequest(t, http.MethodGet, "https://api.github.com/x", "") },
			status:  http.StatusServiceUnavailable, reason: "the gateway lacks the value of the secret alice/github, which the request needs: the table holds no value of it",
		},
		{
			name: "a body above the bound", secret: secret{Value: value, Body: true},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", big+"x")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", big[len(big)-(1<<20):])
			},
			status: http.StatusRequestEntityTooLarge, reason: "the gateway puts a secret in a body of at most 1048576 bytes",
		},
		{
			name: "a compressed body", secret: secret{Value: value, Body: true},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", "GH_TOKEN", "Content-Encoding", "gzip")
			},
			control: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodPost, "https://api.github.com/x", "GH_TOKEN", "Content-Encoding", "identity")
			},
			status: http.StatusUnsupportedMediaType, reason: "the gateway does not put a secret in a body with a Content-Encoding",
		},
		{
			name: "a request for another host than its CONNECT's", secret: secret{Value: value},
			request: func(t *testing.T) *http.Request {
				r := newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
				r.Host = "evil.example.com"
				return r
			},
			control: func(t *testing.T) *http.Request {
				r := newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
				r.Host = "API.github.com:443"
				return r
			},
			status: http.StatusMisdirectedRequest, reason: "the request's host is not the host of its CONNECT",
		},
		{
			name: "a request to change protocol", secret: secret{Value: value},
			request: func(t *testing.T) *http.Request {
				return newRequest(t, http.MethodGet, "https://api.github.com/x", "", "Connection", "Upgrade", "Upgrade", "websocket")
			},
			control: func(t *testing.T) *http.Request { return newRequest(t, http.MethodGet, "https://api.github.com/x", "") },
			status:  http.StatusNotImplemented, reason: "the gateway does not carry a request to change protocol",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, hits := secretFixture(t, []string{"api.github.com"}, tt.secret)
			cl := f.client()
			status, _, _ := do(t, cl, tt.control(t))
			require.Equal(t, http.StatusOK, status, "control: the request without the cause is forwarded")
			require.EqualValues(t, 1, hits.Load())

			status, _, answer := do(t, cl, tt.request(t))
			assert.Equal(t, tt.status, status, answer)
			assert.EqualValues(t, 1, hits.Load(), "the refused request is not forwarded")
			var refused map[string]any
			for _, l := range f.log.lines(t) {
				if l["msg"] == "egress refused" {
					refused = l
				}
			}
			require.NotNil(t, refused, "the refusal is recorded:\n%s", f.log)
			assert.Equal(t, tt.reason, refused["reason"])
			assert.Equal(t, "api.github.com", refused["host"])
		})
	}
}

// proxyClient returns an HTTP client whose proxy is the gateway and that trusts no CA of the
// gateway's, as a client sending http:// URLs needs none.
func (f *fixture) proxyClient() *http.Client {
	proxy := &url.URL{Scheme: "http", Host: f.gatewayAddr()}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
}

func TestGateway_SendsAnHTTPURLToAHostABoundSecretGoesToOverVerifiedTLS(t *testing.T) {
	f, hits := secretFixture(t, []string{"api.github.com"}, secret{Value: value})

	req := newRequest(t, http.MethodGet, "http://api.github.com/x?q=1", "", "Authorization", "Bearer GH_TOKEN")
	req.Header["User-Agent"] = []string{""} // the client sends none
	status, got, _ := do(t, f.proxyClient(), req)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Bearer "+value, got.Header.Get("Authorization"), "the secret is put in, over TLS to the host")
	assert.Equal(t, "/x?q=1", got.URI, "the request goes upstream in origin form, its path and query as they were")
	assert.Equal(t, "api.github.com", got.Host)
	assert.Empty(t, got.Header.Get("User-Agent"), "the gateway adds no User-Agent the client did not send")
	assert.EqualValues(t, 1, hits.Load())
	assert.Equal(t, []netip.AddrPort{netip.AddrPortFrom(publicAddr, 443)}, f.dials(), "a URL with no port goes to the entry of port 443")
	line := f.waitLine("egress request")
	assert.Equal(t, []any{"alice/github"}, line["secrets"])
	assert.EqualValues(t, 443, line["port"])
}

func TestGateway_RefusesAnHTTPURLWhoseDestinationsCertificateDoesNotVerify(t *testing.T) {
	f := newFixture(t)
	f.names["api.github.com"] = []netip.Addr{publicAddr}
	trusted := newIssuer(t)
	f.roots.AddCert(trusted.cert)
	require.NoError(t, f.gw.SetTable(secretTable([]string{"api.github.com"}, secret{Value: value})))
	req := func() *http.Request {
		return newRequest(t, http.MethodGet, "http://api.github.com/x", "", "Authorization", "Bearer GH_TOKEN")
	}

	hits := f.serveEchoTLS(trusted, "api.github.com")
	status, _, _ := do(t, f.proxyClient(), req())
	require.Equal(t, http.StatusOK, status, "control: a certificate of a trusted issuer is taken")

	f.serveEchoTLS(newIssuer(t), "api.github.com")
	status, _, answer := do(t, f.proxyClient(), req())
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, answer, "did not verify")
	assert.EqualValues(t, 1, hits.Load())
	assert.NotContains(t, f.log.String(), marker)
}

func TestGateway_ForwardsAnHTTPURLToAnotherAllowedHostAsPlainHTTPWithNothingPutIn(t *testing.T) {
	f, _ := secretFixture(t, []string{"api.github.com", "plain.example.net:80"}, secret{Value: value})
	f.names["plain.example.net"] = []netip.Addr{publicAddr2}
	hits := f.serveEchoPlain()

	status, got, _ := do(t, f.proxyClient(), newRequest(t, http.MethodGet, "http://plain.example.net/x", "", "X-Seen", "plain"))
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "plain", got.Header.Get("X-Seen"))
	assert.Equal(t, "/x", got.URI)
	assert.Equal(t, []netip.AddrPort{netip.AddrPortFrom(publicAddr2, 80)}, f.dials(), "a URL with no port goes to the entry of port 80 when no secret is bound for 443")
	line := f.waitLine("egress request")
	assert.Nil(t, line["secrets"])

	status, _, answer := do(t, f.proxyClient(), newRequest(t, http.MethodGet, "http://plain.example.net/x", "", "Authorization", "Bearer GH_TOKEN"))
	assert.Equal(t, http.StatusForbidden, status, "a placeholder to a host its secret is not allowed for is refused")
	assert.Contains(t, answer, "not allowed for its host")
	assert.EqualValues(t, 1, hits.Load(), "and not forwarded")
}

func TestGateway_RefusesARequestThatIsNotAnHTTPURLInAbsoluteForm(t *testing.T) {
	f := newFixture(t)
	f.names["api.example.com"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("api.example.com:80")))

	for _, raw := range []string{
		"GET /x HTTP/1.1\r\nHost: api.example.com\r\n\r\n",
		"GET https://api.example.com/x HTTP/1.1\r\nHost: api.example.com\r\n\r\n",
	} {
		resp, _, _ := f.send(raw)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, raw)
		assert.Contains(t, body(t, resp), "http:// URL in absolute form")
	}
	assert.Empty(t, f.dials())
}

func TestGateway_CarriesTheDestinationsAnswerUnchanged(t *testing.T) {
	f := newFixture(t)
	f.names["plain.example.net"] = []netip.Addr{publicAddr}
	require.NoError(t, f.gw.SetTable(table("plain.example.net:80")))
	answer := "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 201 Created\r\nx-lower: Kept\r\nContent-Length: 2\r\n\r\nok"
	up := rawDestination(t, answer)
	f.mu.Lock()
	f.target = up
	f.mu.Unlock()

	resp, _, br := f.send("GET http://plain.example.net/x HTTP/1.1\r\nHost: plain.example.net\r\n\r\n")
	require.Equal(t, http.StatusContinue, resp.StatusCode)
	rest, err := io.ReadAll(br)
	require.NoError(t, err)
	assert.Equal(t, answer, "HTTP/1.1 100 Continue\r\n\r\n"+string(rest), "the answer reaches the workspace byte for byte")
	assert.EqualValues(t, http.StatusCreated, f.waitLine("egress request")["status"], "the final status is recorded")
}

// rawDestination answers one connection with answer after reading a request's headers, and
// returns its address.
func rawDestination(t *testing.T, answer string) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		buf := make([]byte, 4096)
		var got []byte
		for !bytes.Contains(got, []byte("\r\n\r\n")) {
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			got = append(got, buf[:n]...)
		}
		_, _ = io.WriteString(c, answer)
	}()
	return l.Addr().String()
}

package gateway_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

const (
	llmKey         = marker + "sk-ant-api-key"
	llmPlaceholder = "PLACEHOLDER-llm-token-7f3c"
	prompt         = "PROMPT-text-of-the-workspace"
)

var claude = egressapi.SecretRef{Caller: "alice", Name: "claude"}

// llmTable is a table whose workspace, the tests' loopback connections, may reach
// api.anthropic.com and binds llmPlaceholder to the llm secret claude, for api of provider, which
// allows m-a and m-b within limits.
func llmTable(provider string, limits egressapi.LLMLimits) egressapi.Table {
	t := table("api.anthropic.com")
	t.Workspaces[0].Bindings = []egressapi.Binding{{Placeholder: llmPlaceholder, Secret: claude}}
	t.Secrets = []egressapi.Secret{secret{Value: llmKey, Provider: egressapi.ProviderLLM,
		LLM: &egressapi.LLM{Provider: provider, AllowedModels: []string{"m-a", "m-b"}, Limits: limits}}.seal(claude, "api.anthropic.com")}
	return t
}

// upstream is a fake model API: what it was sent, and the answer it gives.
type upstream struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	answer   func(w http.ResponseWriter)
}

func (u *upstream) sent() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.requests...)
}

// serveUpstream starts u over TLS with a certificate the issuer signs for name, and points the
// fixture's dialer at it.
func (f *fixture) serveUpstream(is issuer, name string, u *upstream) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(f.t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, is.cert, &key.PublicKey, is.key)
	require.NoError(f.t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests, u.bodies = append(u.requests, r), append(u.bodies, string(b))
		answer := u.answer
		u.mu.Unlock()
		answer(w)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	f.t.Cleanup(srv.Close)
	f.roots.AddCert(is.cert)
	f.mu.Lock()
	f.target = srv.Listener.Addr().String()
	f.names[name] = []netip.Addr{publicAddr}
	f.mu.Unlock()
}

// setNow sets the time the gateway counts at.
func (f *fixture) setNow(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

// jsonAnswer answers with body as JSON.
func jsonAnswer(body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

// llmRequest sends a request for model through the fixture's LLM listener from the address from,
// to the secret name, with token in header.
func (f *fixture) llmRequest(from netip.Addr, name, header, token, model string) *http.Response {
	f.t.Helper()
	return f.llmSend(from, name, header, token, http.MethodPost,
		`{"model":"`+model+`","messages":[{"role":"user","content":"`+prompt+`"}]}`)
}

// llmSend sends method with body through the fixture's LLM listener from the address from, to the
// secret name, with token in header.
func (f *fixture) llmSend(from netip.Addr, name, header, token, method, body string) *http.Response {
	f.t.Helper()
	f.mu.Lock()
	require.NotEmpty(f.t, f.llmListeners, "the gateway opened no LLM listener")
	addr := f.llmListeners[len(f.llmListeners)-1].Addr().String()
	f.mu.Unlock()
	req, err := http.NewRequest(method, "http://"+addr+"/llm/"+name+"/v1/messages?beta=true", strings.NewReader(body))
	require.NoError(f.t, err)
	if token != "" {
		req.Header.Set(header, token)
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{
		LocalAddr: &net.TCPAddr{IP: from.AsSlice()}}).DialContext}}
	resp, err := c.Do(req)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// usageLine has the gateway log the usage of the minutes that ended by the fixture's time until
// a line for model is logged, and returns it.
func (f *fixture) usageLine(model string) map[string]any {
	var found map[string]any
	require.Eventually(f.t, func() bool {
		// The answer is counted once it is carried whole, which may be after the client read it.
		select {
		case f.tick <- time.Now():
		default:
		}
		for _, l := range f.log.lines(f.t) {
			if l["msg"] == "egress llm usage" && l["model"] == model {
				found = l
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "no usage line for %s:\n%s", model, f.log)
	return found
}

func TestLLM_PutsTheKeyInForAnAllowedModelAndCountsItsAnswersUsage(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{"type":"message","content":[{"type":"text","text":"hi"}],` +
		`"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":7}}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	f.setNow(time.Date(2026, 12, 13, 10, 0, 30, 0, time.UTC))
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{})))

	resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	got := body(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode, got)
	assert.Contains(t, got, `"text":"hi"`, "the answer comes back as it is")
	assert.NotContains(t, got, llmKey, "the workspace never sees the key")
	for k, vs := range resp.Header {
		assert.NotContains(t, strings.Join(vs, " "), llmKey, "nor in the answer's %s", k)
	}
	sent := u.sent()
	require.Len(t, sent, 1)
	assert.Equal(t, llmKey, sent[0].Header.Get("X-Api-Key"), "the upstream sees the real key")
	assert.Empty(t, sent[0].Header.Get("Authorization"))
	assert.Equal(t, "/v1/messages", sent[0].URL.Path, "the path after the secret's name is passed on")
	assert.Equal(t, "beta=true", sent[0].URL.RawQuery)
	assert.Equal(t, "api.anthropic.com", sent[0].Host)
	assert.Contains(t, u.bodies[0], prompt, "the request's body is passed on")

	f.setNow(time.Date(2026, 12, 13, 10, 1, 30, 0, time.UTC))
	l := f.usageLine("m-a")
	assert.Equal(t, "alice/claude", l["secret"])
	assert.Equal(t, workspaceID, l["workspace"])
	assert.Equal(t, "2026-12-13T10:00:00Z", l["minute"])
	assert.EqualValues(t, 1, l["requests"])
	assert.EqualValues(t, 15, l["inputTokens"], "the input and its cache's")
	assert.EqualValues(t, 7, l["outputTokens"])
	assert.EqualValues(t, 0, l["refused"])
	recs := readRecords(t, f.gw, "", 0).Records
	require.Len(t, recs, 1, "the minute's count is a record the host reads")
	require.NotNil(t, recs[0].LLMUsage)
	assert.EqualValues(t, 15, recs[0].LLMUsage.InputTokens)

	log := f.log.String()
	for _, never := range []string{llmKey, llmPlaceholder, prompt, "/v1/messages", "beta=true"} {
		assert.NotContains(t, log, never, "no log line holds the key, the placeholder, the prompt or the path")
	}
}

func TestLLM_PutsAnOpenAIKeyInAsABearerToken(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{"usage":{"prompt_tokens":4,"completion_tokens":6}}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMOpenAI, egressapi.LLMLimits{})))

	resp := f.llmRequest(loopback, "claude", "Authorization", "Bearer "+llmPlaceholder, "m-b")
	require.Equal(t, http.StatusOK, resp.StatusCode, body(t, resp))
	sent := u.sent()
	require.Len(t, sent, 1)
	assert.Equal(t, "Bearer "+llmKey, sent[0].Header.Get("Authorization"))
	assert.Empty(t, sent[0].Header.Get("X-Api-Key"))
	f.setNow(time.Now().Add(time.Minute))
	l := f.usageLine("m-b")
	assert.EqualValues(t, 4, l["inputTokens"])
	assert.EqualValues(t, 6, l["outputTokens"])
}

func TestLLM_CountsTheUsageOfAStreamedAnswerAsItIsCarried(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"usage":{"input_tokens":20,"output_tokens":1}}}`,
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","delta":{"text":"a"}}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"output_tokens":3}}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"output_tokens":9}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		} {
			_, _ = io.WriteString(w, e+"\n\n")
			w.(http.Flusher).Flush()
		}
	}}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{})))

	resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	got := body(t, resp)
	assert.Contains(t, got, `"delta":{"text":"a"}`, "the stream comes back as it is")
	assert.Contains(t, got, "message_stop")
	f.setNow(time.Now().Add(time.Minute))
	l := f.usageLine("m-a")
	assert.EqualValues(t, 20, l["inputTokens"])
	assert.EqualValues(t, 9, l["outputTokens"], "the last count of the output, which message_delta gives so far")
}

func TestLLM_RefusesAWrongTokenOrSourceAndAModelTheSecretDoesNotAllow(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	tb := llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{})
	neighbour := netip.MustParseAddr("127.0.0.2")
	tb.Workspaces = append(tb.Workspaces, egressapi.Workspace{ID: "neighbour", Source: neighbour, Hosts: []string{"api.anthropic.com"}})
	require.NoError(t, f.gw.SetTable(tb))

	resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	require.Equal(t, http.StatusOK, resp.StatusCode, "control: the binding's token, from its workspace, for an allowed model")
	for what, c := range map[string]struct {
		from         netip.Addr
		name, header string
		token, model string
		status       int
	}{
		"another token":                    {loopback, "claude", "X-Api-Key", "PLACEHOLDER-other", "m-a", http.StatusUnauthorized},
		"no token":                         {loopback, "claude", "X-Api-Key", "", "m-a", http.StatusUnauthorized},
		"the token as another bearer":      {loopback, "claude", "Authorization", "Basic " + llmPlaceholder, "m-a", http.StatusUnauthorized},
		"another workspace with the token": {neighbour, "claude", "X-Api-Key", llmPlaceholder, "m-a", http.StatusNotFound},
		"a source of no workspace":         {netip.MustParseAddr("127.0.0.3"), "claude", "X-Api-Key", llmPlaceholder, "m-a", http.StatusForbidden},
		"a secret it does not bind":        {loopback, "other", "X-Api-Key", llmPlaceholder, "m-a", http.StatusNotFound},
		"a model it does not allow":        {loopback, "claude", "X-Api-Key", llmPlaceholder, "m-c", http.StatusForbidden},
		"no model":                         {loopback, "claude", "X-Api-Key", llmPlaceholder, "", http.StatusForbidden},
	} {
		resp := f.llmRequest(c.from, c.name, c.header, c.token, c.model)
		assert.Equal(t, c.status, resp.StatusCode, "%s: %s", what, body(t, resp))
	}
	assert.Len(t, u.sent(), 1, "no refused request reached the upstream")
	f.setNow(time.Now().Add(time.Minute))
	assert.EqualValues(t, 1, f.usageLine("m-c")["refused"], "a model refused is counted refused")
}

// The model checked must be the one the model API runs: encoding/json would match "MODEL" to the
// field and take the last of two "model" keys, while the model API reads the exact key.
func TestLLM_RefusesABodyThatCouldNameAnotherModelUpstream(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{})))

	for what, c := range map[string]struct {
		method, body string
		status       int
	}{
		"an allowed model, with others nested": {http.MethodPost, `{"stream":false,"model":"m-a","metadata":{"model":"m-c","MODEL":"m-c"}}`, http.StatusOK},
		"MODEL after model":                    {http.MethodPost, `{"model":"m-c","MODEL":"m-a"}`, http.StatusBadRequest},
		"MODEL before model":                   {http.MethodPost, `{"MODEL":"m-a","model":"m-c"}`, http.StatusBadRequest},
		"Model alone":                          {http.MethodPost, `{"Model":"m-a"}`, http.StatusBadRequest},
		"model twice, the allowed one last":    {http.MethodPost, `{"model":"m-c","model":"m-a"}`, http.StatusBadRequest},
		"model twice, the allowed one first":   {http.MethodPost, `{"model":"m-a","model":"m-c"}`, http.StatusBadRequest},
		"model twice, once escaped":            {http.MethodPost, `{"model":"m-c","\u006dodel":"m-a"}`, http.StatusBadRequest},
		"another key twice":                    {http.MethodPost, `{"model":"m-a","stream":false,"stream":true}`, http.StatusBadRequest},
		"a model only nested":                  {http.MethodPost, `{"metadata":{"model":"m-a"}}`, http.StatusForbidden},
		"a model that is no string":            {http.MethodPost, `{"model":["m-a"]}`, http.StatusForbidden},
		"a second value after the object":      {http.MethodPost, `{"model":"m-a"}{"model":"m-c"}`, http.StatusForbidden},
		"an array":                             {http.MethodPost, `[{"model":"m-a"}]`, http.StatusForbidden},
		"a GET with no body":                   {http.MethodGet, ``, http.StatusForbidden},
	} {
		resp := f.llmSend(loopback, "claude", "X-Api-Key", llmPlaceholder, c.method, c.body)
		assert.Equal(t, c.status, resp.StatusCode, "%s: %s", what, body(t, resp))
	}
	require.Len(t, u.sent(), 1, "only the control reached the upstream")
	f.setNow(time.Now().Add(time.Minute))
	assert.EqualValues(t, 12, f.usageLine("")["refused"], "each refused body is counted refused, with no model")
}

func TestLLM_RefusesARequestPastALimitWithRetryAfter(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{"usage":{"input_tokens":10,"output_tokens":5}}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	f.setNow(time.Date(2026, 12, 13, 10, 0, 15, 0, time.UTC))
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{RequestsPerMinute: 2, TokensPerDay: 40})))

	for i := range 2 {
		resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
		require.Equal(t, http.StatusOK, resp.StatusCode, "request %d of the minute's 2", i+1)
	}
	resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "the third request of the minute")
	assert.Equal(t, "45", resp.Header.Get("Retry-After"), "until the minute ends")
	l := f.waitLine("egress llm limit")
	assert.Equal(t, egressapi.LimitRequestsPerMinute, l["limit"])
	assert.Equal(t, "alice/claude", l["secret"])
	recs := readRecords(t, f.gw, "", 0).Records
	require.Len(t, recs, 1, "the limit hit is a record the host reads")
	require.NotNil(t, recs[0].LLMLimit)
	assert.Equal(t, egressapi.LimitRequestsPerMinute, recs[0].LLMLimit.Limit)
	assert.Equal(t, "alice/claude", recs[0].LLMLimit.Secret.String())

	f.setNow(time.Date(2026, 12, 13, 10, 1, 15, 0, time.UTC))
	resp = f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	require.Equal(t, http.StatusOK, resp.StatusCode, "control: the next minute takes requests again, at 30 of the day's 40 tokens")
	require.Eventually(t, func() bool {
		n := 0
		for _, l := range f.log.lines(t) {
			if l["msg"] == "egress llm" {
				n++
			}
		}
		return n == 3
	}, 5*time.Second, 10*time.Millisecond, "the three answers are counted, which is logged after")
	resp = f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "the day's tokens are spent")
	assert.Equal(t, "50325", resp.Header.Get("Retry-After"), "until the day (UTC) ends")
	assert.Len(t, u.sent(), 3, "no refused request reached the upstream")
}

func TestLLM_DropsAWorkspacesBindingWithTheTableThatNoLongerHoldsIt(t *testing.T) {
	f := newFixture(t)
	u := &upstream{answer: jsonAnswer(`{}`)}
	f.serveUpstream(newIssuer(t), "api.anthropic.com", u)
	require.NoError(t, f.gw.SetTable(llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{})))
	resp := f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	require.Equal(t, http.StatusOK, resp.StatusCode, "control: the bound secret is put in")

	require.NoError(t, f.gw.SetTable(table("api.anthropic.com")), "the Machine stopped: its binding is gone")
	resp = f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	gone := table()
	gone.Workspaces = nil
	require.NoError(t, f.gw.SetTable(gone), "and its workspace too")
	resp = f.llmRequest(loopback, "claude", "X-Api-Key", llmPlaceholder, "m-a")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Len(t, u.sent(), 1)
}

func TestLLM_ACONNECTToTheModelAPIsHostTunnelsUntouched(t *testing.T) {
	for what, tb := range map[string]egressapi.Table{
		"a workspace that binds no llm secret": table("api.anthropic.com"),
		"a workspace that binds one":           llmTable(egressapi.LLMAnthropic, egressapi.LLMLimits{}),
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			f.names["api.anthropic.com"] = []netip.Addr{publicAddr}
			require.NoError(t, f.gw.SetTable(tb))
			_, ok := f.gw.Authority(workspaceID)
			assert.False(t, ok, "the gateway makes the workspace no CA, so it opens no TLS")
			resp, c, br := f.send(connectTo("api.anthropic.com:443"))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			_, err := io.WriteString(c, "\x16\x03\x01client hello bytes")
			require.NoError(t, err)
			got := make([]byte, len("\x16\x03\x01client hello bytes"))
			_, err = io.ReadFull(br, got)
			require.NoError(t, err)
			assert.Equal(t, "\x16\x03\x01client hello bytes", string(got), "the bytes reach the host as they were sent, and its answer comes back")
			_ = c.Close()
			assert.Equal(t, "carried", f.waitLine("egress tunnel")["outcome"])
		})
	}
}

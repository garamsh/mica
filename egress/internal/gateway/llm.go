package gateway

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mvmd/egress/internal/provider"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/wire"
)

// maxLLMBody bounds a request the LLM listener reads to find its model; a larger one is refused
// 413.
const maxLLMBody = 32 << 20

// llmPort is wire.LLMPort as a number.
var llmPort = func() uint16 {
	ap := netip.MustParseAddrPort("0.0.0.0:" + wire.LLMPort)
	return ap.Port()
}()

// DefaultListenLLM opens the LLM listener at addr's wire.LLMPort, as DefaultListen opens the proxy's.
func DefaultListenLLM(addr netip.Addr) (net.Listener, error) {
	return ListenFreebind(netip.AddrPortFrom(addr, llmPort))
}

// llmHeaders are the request headers that carry a model API's key, which the LLM listener reads
// the placeholder from and never carries on.
var llmHeaders = []string{"X-Api-Key", "Authorization"}

// serveLLM answers a request at the LLM listener (ADR 0111): /llm/<secret>/<path> from a workspace
// that binds its caller's LLM secret of that name, with the binding's placeholder in place of the
// key, goes to the secret's one host at <path>, over TLS that verifies the host, with the key put
// in, for a model the secret allows and within its limits; its answer comes back as it is, and its
// usage is counted. Its record, like every record of the gateway, holds no path, header value,
// prompt or answer.
func (g *Gateway) serveLLM(w http.ResponseWriter, r *http.Request) {
	now := g.conf.Now()
	rec := llmRecord{record: record{method: r.Method, port: llmPort}}
	tag, onSocket := socketOfRequest(r)
	if onSocket {
		rec.socket, rec.port = tag.path, 0
	} else if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		rec.source = ap.Addr().Unmap()
	}
	st := g.state.Load()
	if st == nil {
		g.refuseLLM(w, rec, refusal{http.StatusServiceUnavailable, "the gateway holds no table"})
		return
	}
	var at *socketTag
	if onSocket {
		at = &tag
	}
	ws, reason, ok := st.workspaceOf(rec.source, at)
	if !ok {
		g.refuseLLM(w, rec, refusal{http.StatusForbidden, reason})
		return
	}
	rec.workspace = ws.ID
	name, path, ok := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/llm/"), "/")
	if !ok || !strings.HasPrefix(r.URL.EscapedPath(), "/llm/") {
		g.refuseLLM(w, rec, refusal{http.StatusNotFound, "the path is not /llm/<secret>/<path>"})
		return
	}
	b, ok := ws.LLMBinding(name)
	if !ok {
		g.refuseLLM(w, rec, refusal{http.StatusNotFound, "the workspace binds no llm secret of that name"})
		return
	}
	rec.secret = b.Secret.String()
	if !placeholderOf(r, b.Placeholder) {
		g.refuseLLM(w, rec, refusal{http.StatusUnauthorized, "the request carries no placeholder of the binding in x-api-key or Authorization"})
		return
	}
	if b.Value == "" {
		g.refuseLLM(w, rec, refusal{http.StatusServiceUnavailable, "the gateway lacks the secret's value: " + b.Lacks})
		return
	}
	to := b.Hosts[0]
	rec.host = to.Name()
	if !ws.Permits(to.Name(), to.Port()) {
		g.refuseLLM(w, rec, refusal{http.StatusForbidden, "the secret's host is not one of the workspace's hosts"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxLLMBody+1))
	if err != nil {
		g.refuseLLM(w, rec, refusal{http.StatusBadRequest, "the request's body could not be read"})
		return
	}
	if len(body) > maxLLMBody {
		g.refuseLLM(w, rec, refusal{http.StatusRequestEntityTooLarge, "the request's body is above " + strconv.Itoa(maxLLMBody) + " bytes"})
		return
	}
	u := use{workspace: ws.ID, secret: b.Secret}
	rec.model, err = modelOf(body)
	if err != nil {
		g.meter.refuse(u, "", now)
		g.refuseLLM(w, rec, refusal{http.StatusBadRequest, err.Error()})
		return
	}
	if !b.LLM.Allows(rec.model) {
		g.meter.refuse(u, rec.model, now)
		g.refuseLLM(w, rec, refusal{http.StatusForbidden, "the request names no model the secret allows"})
		return
	}
	if limit, until := g.meter.admit(u, rec.model, b.LLM.Limits, now); limit != "" {
		g.conf.Log.Warn("egress llm limit", "workspace", ws.ID, "secret", rec.secret, "model", rec.model,
			"limit", limit, "at", now.UTC(), "retryAfter", until.UTC())
		g.records.add(egressapi.Record{LLMLimit: &egressapi.LLMLimit{Workspace: ws.ID, Secret: b.Secret, Model: rec.model, Limit: limit, At: now.UTC(), RetryAfter: until.UTC()}})
		w.Header().Set("Retry-After", strconv.FormatInt(int64(until.Sub(now).Round(time.Second)/time.Second), 10))
		g.refuseLLM(w, rec, refusal{http.StatusTooManyRequests, "the request is past the secret's " + limit + " limit"})
		return
	}

	authority := to.Name()
	if to.Port() != 443 {
		authority += ":" + strconv.Itoa(int(to.Port()))
	}
	target := "https://" + authority + "/" + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	up, err := url.Parse(target)
	if err != nil {
		g.refuseLLM(w, rec, refusal{http.StatusBadRequest, "the path is not one the gateway can send on"})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, up.String(), bytes.NewReader(body))
	if err != nil {
		g.refuseLLM(w, rec, refusal{http.StatusBadRequest, "the request could not be sent on"})
		return
	}
	req.Header = r.Header.Clone()
	for _, h := range append(append(connectionHeaders(r.Header), llmHeaders...), "Accept-Encoding") {
		req.Header.Del(h)
	}
	// An answer the gateway can read the usage of is not compressed.
	req.Header.Set("Accept-Encoding", "identity")
	if b.LLM.Provider == egressapi.LLMOpenAI {
		req.Header.Set("Authorization", "Bearer "+string(b.Value))
	} else {
		req.Header.Set("X-Api-Key", string(b.Value))
	}
	resp, err := g.llmClient.Do(req)
	if err != nil {
		g.meter.count(u, rec.model, now, 0, 0)
		g.refuseLLM(w, rec, refusal{http.StatusBadGateway, "the model API did not answer: " + reasonOf(err)})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range connectionHeaders(resp.Header) {
		resp.Header.Del(h)
	}
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	scan := &usageScan{stream: strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = scan.Write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	scan.end()
	g.meter.count(u, rec.model, now, scan.in, scan.out)
	g.conf.Log.Info("egress llm", append(rec.attrs(), "outcome", "forwarded", "status", resp.StatusCode,
		"inputTokens", scan.in, "outputTokens", scan.out)...)
}

// llmRecord is the record of a request at the LLM listener: a record, and the secret's name and
// the model the request names.
type llmRecord struct {
	record
	secret string
	model  string
}

func (r llmRecord) attrs() []any {
	return append(r.record.attrs(), "listener", "llm", "secret", r.secret, "model", r.model)
}

func (g *Gateway) refuseLLM(w http.ResponseWriter, rec llmRecord, r refusal) {
	g.conf.Log.Warn("egress refused", append(rec.attrs(), "outcome", "refused", "status", r.status, "reason", r.reason)...)
	http.Error(w, r.reason, r.status)
}

// placeholderOf reports whether r carries placeholder in place of a model API's key: x-api-key, or
// Authorization as a bearer token, compared in constant time.
func placeholderOf(r *http.Request, placeholder string) bool {
	for _, v := range []string{r.Header.Get("X-Api-Key"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")} {
		if v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(placeholder)) == 1 {
			return true
		}
	}
	return false
}

// errAmbiguousModel is a body whose model an upstream could read otherwise than the gateway: one
// that holds a top-level key twice, or a key other than "model" that is "model" under case folding.
// encoding/json matches a field's name without case and takes the last match, while a model API
// reads the exact key, so such a body would pass the check with one model and run another.
var errAmbiguousModel = errors.New("the body names its model more than once or under another case")

// modelOf returns the model a request's JSON body names at its exact top-level key "model", or ""
// for a body that is not one JSON object, names none, or names what is not a model's name, so that
// no record holds what a workspace put there. A body the upstream could read another model from is
// errAmbiguousModel.
func modelOf(body []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", nil
	}
	var model string
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", nil
		}
		key, _ := t.(string)
		if seen[key] || (key != "model" && strings.EqualFold(key, "model")) {
			return "", errAmbiguousModel
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return "", nil
		}
		if key == "model" && json.Unmarshal(v, &model) != nil {
			model = ""
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", nil
	}
	if _, err := dec.Token(); err != io.EOF || !egressapi.IsModel(model) {
		return "", nil
	}
	return model, nil
}

// connectionHeaders returns the hop-by-hop headers of h, with those its Connection header names.
func connectionHeaders(h http.Header) []string {
	out := append([]string(nil), hopByHop...)
	for _, v := range h.Values("Connection") {
		for f := range strings.SplitSeq(v, ",") {
			if f = strings.TrimSpace(f); f != "" {
				out = append(out, f)
			}
		}
	}
	return out
}

// reasonOf is the reason of a failed request to a model API: a dial's refusal as the address check
// gave it, else that it failed, without the error's text, which may name the URL and so its path.
func reasonOf(err error) string {
	if d, ok := errors.AsType[*provider.DialError](err); ok {
		return d.Reason
	}
	return "the request failed"
}

// logUsage logs the counts of each minute that ended, at each tick, until the gateway is closed.
func (g *Gateway) logUsage(tick <-chan time.Time) {
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-tick:
		}
		now := g.conf.Now()
		usage := g.meter.take(now)
		g.records.close(now, usage)
		for _, u := range usage {
			g.conf.Log.Info("egress llm usage", "workspace", u.Workspace, "secret", u.Secret.String(), "model", u.Model,
				"minute", u.Minute.UTC(), "requests", u.Requests, "inputTokens", u.InputTokens, "outputTokens", u.OutputTokens, "refused", u.Refused)
		}
	}
}

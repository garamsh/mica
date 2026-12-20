package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/wire"
)

// Client calls one Node's API.
type Client struct {
	base string
	http *http.Client
}

// Dial returns a Client for the Node at node, an IP address with or without a port; when node is
// empty it is the file's first endpoint. It speaks TLS 1.3 only, trusts the file's authority and
// presents the file's pair. Nothing is sent until a call. A serverName is the name the Node's
// certificate is verified against in place of the address, and empty verifies the address.
func Dial(f File, node, serverName string) (*Client, error) {
	return DialPort(f, node, wire.NodeAPIPort, serverName)
}

// DialPort is Dial for a server whose port is port when node names none: the host API's.
func DialPort(f File, node, port, serverName string) (*Client, error) {
	hc, addr, err := mtls(f, node, port, serverName)
	if err != nil {
		return nil, err
	}
	return &Client{base: "https://" + addr, http: hc}, nil
}

// mtls returns the HTTP client that speaks TLS 1.3 only, trusts the file's authority and presents
// its pair, and the address it dials: node, or the file's first endpoint when node is empty, with
// port when it names none. A serverName is the name the server's certificate is verified against in
// place of the address; empty verifies the address. The authority is trusted by its subject and
// key, so a re-signing of it the server presents is a root once the file's certificate has ended
// (naru ADR 0124).
func mtls(f File, node, port, serverName string) (*http.Client, string, error) {
	if node == "" {
		node = f.Endpoints[0]
	}
	addr, err := AddressPort(node, port)
	if err != nil {
		return nil, "", err
	}
	anchors := identity.Certificates([]byte(f.CA))
	if len(anchors) == 0 {
		return nil, "", errors.New("the client file's ca is not a PEM certificate")
	}
	pair, err := tls.X509KeyPair([]byte(f.Certificate), []byte(f.Key))
	if err != nil {
		return nil, "", fmt.Errorf("the client file's certificate and key: %w", err)
	}
	name := serverName
	if name == "" {
		name, _, _ = net.SplitHostPort(addr)
	}
	conf, err := identity.KeyPinnedTLS(anchors, name, &pair)
	if err != nil {
		return nil, "", err
	}
	conf.ServerName = serverName
	return &http.Client{Transport: &http.Transport{TLSClientConfig: conf}}, addr, nil
}

// StatusError is a refusal or a failure the Node answered with, which is any status but 2xx.
type StatusError struct {
	Status  int
	Message string
	// Fields name what a 422 concerns.
	Fields []string
}

func (e *StatusError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s: %s", e.Status, http.StatusText(e.Status), e.Message)
	if len(e.Fields) > 0 {
		fmt.Fprintf(&b, " (fields: %s)", strings.Join(e.Fields, ", "))
	}
	return b.String()
}

// maxBody bounds what is read of a response that is parsed whole.
const maxBody = 16 << 20

// request is one call to the Node API. Body is sent as it is, ContentLength bytes long when that is
// above zero, with ContentType; Header adds to those.
type request struct {
	method, path  string
	body          io.Reader
	contentLength int64
	contentType   string
	header        map[string]string
}

// raw sends r and returns the answer when its status is 2xx, and a *StatusError when it is not. Every
// call, the streamed uploads among them, goes through it.
func (c *Client) raw(ctx context.Context, r request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, c.base+r.path, r.body)
	if err != nil {
		return nil, err
	}
	if r.contentLength > 0 {
		req.ContentLength = r.contentLength
	}
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	for k, v := range r.header {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		route, _, _ := strings.Cut(r.path, "?")
		return nil, fmt.Errorf("%s %s: %w", r.method, route, err)
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, statusError(resp)
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	r := request{method: method, path: path}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r.body, r.contentType = bytes.NewReader(b), "application/json"
	}
	return c.raw(ctx, r)
}

// statusError reads the body of a response that is not 200. A body that is not the Node API's
// error shape is reported as its text, cut short.
func statusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	var body struct {
		Error  string   `json:"error"`
		Fields []string `json:"fields"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Error == "" {
		text := strings.TrimSpace(string(raw))
		if len(text) > 200 {
			text = text[:200] + "..."
		}
		return &StatusError{Status: resp.StatusCode, Message: text}
	}
	return &StatusError{Status: resp.StatusCode, Message: body.Error, Fields: body.Fields}
}

func (c *Client) getJSON(ctx context.Context, path string, into any) error {
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(into); err != nil {
		return fmt.Errorf("GET %s: the answer is not what the Node API sends: %w", path, err)
	}
	return nil
}

// Version is GET /v1/version.
type Version struct {
	Version       string  `json:"version"`
	BootID        string  `json:"bootId"`
	UptimeSeconds float64 `json:"uptimeSeconds"`
	// Slot is the boot slot this boot came from.
	Slot string `json:"slot"`
	// LastUpgrade is how the Node's last upgrade ended, and nil while none has.
	LastUpgrade *Outcome `json:"lastUpgrade"`
}

// Outcome is how the Node's last upgrade ended.
type Outcome struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Result string `json:"result"`
	Reason string `json:"reason"`
	Time   string `json:"time"`
}

// Version returns the Node's naru version, boot ID, uptime, boot slot and last upgrade.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var v Version
	err := c.getJSON(ctx, "/v1/version", &v)
	return v, err
}

// Service is one entry of GET /v1/services.
type Service struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	PID       int    `json:"pid"`
	Restarts  int    `json:"restarts"`
	StartedAt string `json:"startedAt"`
	// Extension is the system extension the service's binary comes from, and empty for a service of the image.
	Extension string `json:"extension"`
}

// Services returns each service's state.
func (c *Client) Services(ctx context.Context) ([]Service, error) {
	var body struct {
		Services []Service `json:"services"`
	}
	err := c.getJSON(ctx, "/v1/services", &body)
	return body.Services, err
}

// Logs copies the kept lines of a service to w. With follow it keeps copying each new line until
// ctx ends, which is not an error.
func (c *Client) Logs(ctx context.Context, service string, follow bool, w io.Writer) error {
	path := "/v1/services/" + url.PathEscape(service) + "/logs"
	if follow {
		path += "?follow=true"
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(w, resp.Body); err != nil && ctx.Err() == nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// Config is GET /v1/config: the revision and the document, the configuration with private material
// redacted and its status, left as the JSON the Node sent.
type Config struct {
	Revision int             `json:"revision"`
	Config   json.RawMessage `json:"config"`
}

// Config returns the Node's stored configuration.
func (c *Client) Config(ctx context.Context) (Config, error) {
	var v Config
	err := c.getJSON(ctx, "/v1/config", &v)
	return v, err
}

// Apply modes.
const (
	NoReboot = "no-reboot"
	Staged   = "staged"
	Reboot   = "reboot"
)

// Action is one thing an apply did, or with a dry run would do.
type Action struct {
	Action string `json:"action"`
	Target string `json:"target"`
}

// Applied is the answer to POST /v1/config.
type Applied struct {
	Revision int      `json:"revision"`
	Mode     string   `json:"mode"`
	DryRun   bool     `json:"dryRun"`
	Actions  []Action `json:"actions"`
}

// Apply merge-patches the Node's configuration at revision with patch. The Node refuses a revision
// that is no longer its own with a 409 StatusError.
func (c *Client) Apply(ctx context.Context, revision int, patch map[string]any, mode string, dryRun bool) (Applied, error) {
	if mode != NoReboot && mode != Staged && mode != Reboot {
		return Applied{}, fmt.Errorf("the mode %q is not %s, %s or %s", mode, NoReboot, Staged, Reboot)
	}
	resp, err := c.do(ctx, http.MethodPost, "/v1/config", map[string]any{"revision": revision, "patch": patch, "mode": mode, "dryRun": dryRun})
	if err != nil {
		return Applied{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var a Applied
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&a); err != nil {
		return Applied{}, fmt.Errorf("POST /v1/config: the answer is not what the Node API sends: %w", err)
	}
	return a, nil
}

// Reboot asks the Node to stop its services and reboot, and returns the actions it accepted. The
// Node answers before it reboots, and its connection then ends.
func (c *Client) Reboot(ctx context.Context) ([]Action, error) {
	resp, err := c.do(ctx, http.MethodPost, "/v1/reboot", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Actions []Action `json:"actions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body); err != nil {
		return nil, fmt.Errorf("POST /v1/reboot: the answer is not what the Node API sends: %w", err)
	}
	return body.Actions, nil
}

// Upgrade streams the bundle read from bundle, size bytes long, to the Node, which is told its
// SHA-256, sum, and returns the actions the Node accepted. The Node answers before it reboots.
func (c *Client) Upgrade(ctx context.Context, sum string, bundle io.Reader, size int64) ([]Action, error) {
	path := "/v1/upgrade?" + url.Values{"sha256": {sum}}.Encode()
	resp, err := c.raw(ctx, request{method: http.MethodPost, path: path, body: bundle, contentLength: size, contentType: "application/x-tar"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Actions []Action `json:"actions"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body); err != nil {
		return nil, fmt.Errorf("POST /v1/upgrade: the answer is not what the Node API sends: %w", err)
	}
	return body.Actions, nil
}

// SignerPath is where the Node API forwards the signer's /v1 paths: SignerPath+"/operator" reaches
// the signer's /v1/operator.
const SignerPath = "/v1/signer"

// signerAnswerMax bounds what is read of the signer's answer.
const signerAnswerMax = 1 << 20

package nodeauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi"
)

// authzenLifetime is how long a ServiceAccount token the node agent requests
// for the decision server lasts; it is renewed at four fifths of that.
const authzenLifetime = 10 * time.Minute

// prepareWait bounds what is fetched before the first decision.
const prepareWait = 10 * time.Second

// authZEN asks an OpenID AuthZEN decision server's Access Evaluation API
// (ADR 0125 items 6 and 8).
type authZEN struct {
	cfg        AuthZEN
	client     *http.Client
	credential func(ctx context.Context) (string, error)
	node       string
	log        *slog.Logger

	mu       sync.Mutex
	endpoint string
}

func newAuthZEN(cfg AuthZEN, api *APIServer, nodeName string, log *slog.Logger) (*authZEN, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if cfg.CertificateAuthority != "" {
		ca, err := os.ReadFile(cfg.CertificateAuthority)
		if err != nil {
			return nil, fmt.Errorf("the decision server's CA: %w", err)
		}
		if !roots.AppendCertsFromPEM(ca) {
			return nil, errors.New("the decision server's CA file holds no PEM certificate")
		}
	}
	tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	z := &authZEN{cfg: cfg, node: nodeName, log: log, endpoint: cfg.EvaluationEndpoint}
	switch c := cfg.Client; {
	case c.TLS != nil:
		pair, err := watchKeyPair(*c.TLS)
		if err != nil {
			return nil, fmt.Errorf("the decision server's client pair: %w", err)
		}
		tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return pair.get() }
	case c.OAuth2 != nil:
		z.credential = (&clientCredentials{cfg: *c.OAuth2, client: &http.Client{
			Transport: &http.Transport{TLSClientConfig: tlsConfig.Clone()},
			Timeout:   10 * time.Second,
		}}).token
	case c.ServiceAccountToken != nil:
		if api == nil {
			return nil, errors.New("a ServiceAccount token for the decision server needs the API server")
		}
		z.credential = (&requestedToken{api: api, audience: c.ServiceAccountToken.Audience}).token
	}
	z.client = &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}}
	return z, nil
}

// evaluationEndpoint answers the Access Evaluation endpoint, from the
// configuration or else the server's metadata document.
func (z *authZEN) evaluationEndpoint(ctx context.Context) (string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.endpoint != "" {
		return z.endpoint, nil
	}
	var meta struct {
		Endpoint string `json:"access_evaluation_endpoint"`
	}
	if err := getJSON(ctx, z.client, strings.TrimSuffix(z.cfg.URL, "/")+"/.well-known/authzen-configuration", "application/json", &meta); err != nil {
		return "", fmt.Errorf("the decision server's metadata: %w", err)
	}
	if err := httpsURL(meta.Endpoint); err != nil {
		return "", fmt.Errorf("the decision server's access_evaluation_endpoint: %w", err)
	}
	z.endpoint = meta.Endpoint
	return z.endpoint, nil
}

// evaluation is an Access Evaluation request.
type evaluation struct {
	Subject  entity         `json:"subject"`
	Resource entity         `json:"resource"`
	Action   action         `json:"action"`
	Context  map[string]any `json:"context"`
}

type entity struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
}

type action struct {
	Name       string         `json:"name"`
	Properties map[string]any `json:"properties,omitempty"`
}

// evaluationOf answers the request ADR 0125 item 6 makes of access.
func (z *authZEN) evaluationOf(a node.Access, now time.Time) evaluation {
	groups := a.Caller.Groups
	if groups == nil {
		groups = []string{}
	}
	attributes := a.Caller.Attributes
	if attributes == nil {
		attributes = map[string][]string{}
	}
	labels := a.Resource.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	evalContext := map[string]any{
		"time": now.UTC().Format(time.RFC3339), "request_id": a.RequestID,
		"remote_address": a.RemoteAddress, "node": z.node,
	}
	if !a.Caller.Actor.IsZero() {
		bot := map[string]any{"type": "bot", "id": a.Caller.Actor.Subject}
		if a.Caller.Actor.Issuer != "" {
			bot["properties"] = map[string]any{"iss": a.Caller.Actor.Issuer}
		}
		evalContext["actor"] = bot
	}
	resource := entity{Type: "sandbox", ID: a.Resource.Namespace + "/" + a.Resource.Name, Properties: map[string]any{
		"namespace": a.Resource.Namespace, "name": a.Resource.Name, "uid": a.Resource.PodUID, "labels": labels,
	}}
	// A role on the Sandbox is a resource of its own (ADR 0232 item 7).
	if a.Resource.Role != "" {
		resource.Type = computerapi.ResourceTypeRole
		resource.ID += "/" + a.Resource.Role
		resource.Properties[computerapi.PropertyRole] = a.Resource.Role
	}
	return evaluation{
		Subject: entity{Type: "caller", ID: a.Caller.Name, Properties: map[string]any{
			"source": a.Caller.Source, "issuer": a.Caller.Issuer, "groups": groups, "attributes": attributes,
		}},
		Resource: resource,
		Action:   action{Name: string(a.Action), Properties: actionProperties(a.ActionProperties)},
		Context:  evalContext,
	}
}

// actionProperties answers an action's properties as the request carries
// them: the guest path of a file action, the guest port of a port action
// but the listing, none for any other.
func actionProperties(p map[string]string) map[string]any {
	if len(p) == 0 {
		return nil
	}
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

func (z *authZEN) decide(ctx context.Context, a node.Access) (bool, error) {
	endpoint, err := z.evaluationEndpoint(ctx)
	if err != nil {
		return false, err
	}
	body, err := json.Marshal(z.evaluationOf(a, time.Now()))
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Request-ID", a.RequestID)
	if z.credential != nil {
		token, err := z.credential(ctx)
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	var answer struct {
		Decision json.RawMessage `json:"decision"`
		Context  map[string]any  `json:"context"`
	}
	if err := doJSON(z.client, req, &answer); err != nil {
		return false, fmt.Errorf("the decision server: %w", err)
	}
	var decision *bool
	if err := json.Unmarshal(answer.Decision, &decision); err != nil || decision == nil {
		return false, errors.New("the decision server's answer has no boolean decision")
	}
	if len(answer.Context) > 0 {
		z.log.Info("node API decision context", "request_id", a.RequestID, "decision", *decision, "keys", slices.Sorted(maps.Keys(answer.Context)))
	}
	return *decision, nil
}

// bearerToken is a token and when to stop using it.
type bearerToken struct {
	value string
	until time.Time
}

// clientCredentials gets an access token by OAuth 2.0 client credentials
// (RFC 6749 §4.4), reading the secret file at each request.
type clientCredentials struct {
	cfg    OAuth2Client
	client *http.Client

	mu     sync.Mutex
	cached bearerToken
}

func (c *clientCredentials) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached.value != "" && time.Now().Before(c.cached.until) {
		return c.cached.value, nil
	}
	secret, err := os.ReadFile(c.cfg.ClientSecretFile)
	if err != nil {
		return "", fmt.Errorf("the decision server's client secret: %w", err)
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	if len(c.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(c.cfg.Scopes, " "))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(strings.TrimSpace(string(secret))))
	var answer struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := doJSON(c.client, req, &answer); err != nil {
		return "", fmt.Errorf("the decision server's access token: %w", err)
	}
	if answer.AccessToken == "" || !strings.EqualFold(answer.TokenType, "bearer") {
		return "", errors.New("the decision server's access token: the answer is no bearer token")
	}
	lifetime := time.Duration(answer.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = time.Minute
	}
	c.cached = bearerToken{value: answer.AccessToken, until: time.Now().Add(lifetime * 4 / 5)}
	return c.cached.value, nil
}

// requestedToken is a token of the node agent's own ServiceAccount for an
// audience, requested by TokenRequest.
type requestedToken struct {
	api      *APIServer
	audience string

	mu     sync.Mutex
	cached bearerToken
}

func (r *requestedToken) token(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached.value != "" && time.Now().Before(r.cached.until) {
		return r.cached.value, nil
	}
	issued := time.Now()
	value, expires, err := r.api.RequestToken(ctx, r.audience, authzenLifetime)
	if err != nil {
		return "", err
	}
	r.cached = bearerToken{value: value, until: issued.Add(expires.Sub(issued) * 4 / 5)}
	return value, nil
}

// prepare fetches what the first decision would otherwise wait for: the
// endpoint and the credential. A failure is left for the first call to meet.
func (z *authZEN) prepare(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, prepareWait)
	defer cancel()
	if _, err := z.evaluationEndpoint(ctx); err != nil {
		z.log.Warn("node API decision server not reached yet", "error", err)
	}
	if z.credential != nil {
		if _, err := z.credential(ctx); err != nil {
			z.log.Warn("node API decision server credential not had yet", "error", err)
		}
	}
}

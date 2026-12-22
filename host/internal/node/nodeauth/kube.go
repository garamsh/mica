package nodeauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The files and variables a Pod's ServiceAccount is given in the cluster.
const (
	inClusterDir   = "/var/run/secrets/kubernetes.io/serviceaccount"
	serviceHostEnv = "KUBERNETES_SERVICE_HOST"
	servicePortEnv = "KUBERNETES_SERVICE_PORT"
)

// maxAPIBody bounds an answer read from the API server or a decision server.
const maxAPIBody = 4 << 20

// APIServer is the cluster's API server, reached as the node agent's own
// ServiceAccount: the cluster issuer's keys, SubjectAccessReviews and
// TokenRequests go through it.
type APIServer struct {
	base      string
	client    *http.Client
	tokenFile string
	namespace string
}

// InCluster answers the API server the Pod's environment names, with the
// ServiceAccount files mounted at the usual place.
func InCluster() (*APIServer, error) {
	host, port := os.Getenv(serviceHostEnv), os.Getenv(servicePortEnv)
	if host == "" || port == "" {
		return nil, fmt.Errorf("not in a cluster: %s and %s are not set", serviceHostEnv, servicePortEnv)
	}
	ns, err := os.ReadFile(inClusterDir + "/namespace")
	if err != nil {
		return nil, fmt.Errorf("the ServiceAccount's namespace: %w", err)
	}
	return NewAPIServer("https://"+net.JoinHostPort(host, port), inClusterDir+"/ca.crt", inClusterDir+"/token", strings.TrimSpace(string(ns)))
}

// NewAPIServer answers the API server at base, trusted by the CA bundle at
// caFile and called with the token kubelet keeps at tokenFile, for a
// ServiceAccount of namespace.
func NewAPIServer(base, caFile, tokenFile, namespace string) (*APIServer, error) {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("the API server's CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the API server's CA file holds no PEM certificate")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &APIServer{
		base:      strings.TrimRight(base, "/"),
		client:    &http.Client{Transport: transport, Timeout: 30 * time.Second},
		tokenFile: tokenFile,
		namespace: namespace,
	}, nil
}

// do sends a request as the node agent's ServiceAccount and decodes a 2xx
// JSON answer into out.
func (a *APIServer) do(ctx context.Context, method, path string, in, out any) error {
	return a.doAccepting(ctx, method, path, "application/json", in, out)
}

// doAccepting is do with the Accept header given.
func (a *APIServer) doAccepting(ctx context.Context, method, path, accept string, in, out any) error {
	req, err := a.request(ctx, method, path, accept, "application/json", in)
	if err != nil {
		return err
	}
	return doJSON(a.client, req, out)
}

// request answers a request as the node agent's ServiceAccount, accepting
// accept, its body in encoded as JSON and sent as contentType. The token
// file is read at every call, since kubelet rotates it.
func (a *APIServer) request(ctx context.Context, method, path, accept, contentType string, in any) (*http.Request, error) {
	token, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("the node agent's ServiceAccount token: %w", err)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", accept)
	if in != nil {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

// statusError is an answer that is not 2xx: its status, not its body.
type statusError struct {
	method, url, status string
	code                int
}

func (e *statusError) Error() string { return e.method + " " + e.url + " answered " + e.status }

// doJSON sends req and decodes a 2xx JSON answer into out; anything else is
// a *statusError.
func doJSON(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIBody))
		return &statusError{method: req.Method, url: req.URL.Redacted(), status: resp.Status, code: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAPIBody)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: the answer is not the JSON expected: %w", req.Method, req.URL.Redacted(), err)
	}
	return nil
}

// tokenRequest is a TokenRequest's spec and status (authentication.k8s.io/v1).
type tokenRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Audiences         []string `json:"audiences"`
		ExpirationSeconds int64    `json:"expirationSeconds"`
	} `json:"spec"`
	Status struct {
		Token               string    `json:"token"`
		ExpirationTimestamp time.Time `json:"expirationTimestamp"`
	} `json:"status"`
}

// RequestToken answers a token of the node agent's own ServiceAccount for
// audience, lasting about lifetime, and when it ends.
func (a *APIServer) RequestToken(ctx context.Context, audience string, lifetime time.Duration) (string, time.Time, error) {
	name, err := a.serviceAccountName()
	if err != nil {
		return "", time.Time{}, err
	}
	var req tokenRequest
	req.APIVersion, req.Kind = "authentication.k8s.io/v1", "TokenRequest"
	req.Spec.Audiences = []string{audience}
	req.Spec.ExpirationSeconds = int64(lifetime / time.Second)
	var out tokenRequest
	path := "/api/v1/namespaces/" + a.namespace + "/serviceaccounts/" + name + "/token"
	if err := a.do(ctx, http.MethodPost, path, req, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("request a ServiceAccount token: %w", err)
	}
	if out.Status.Token == "" {
		return "", time.Time{}, errors.New("request a ServiceAccount token: the answer holds no token")
	}
	return out.Status.Token, out.Status.ExpirationTimestamp, nil
}

// serviceAccountName reads the node agent's ServiceAccount's name from the
// subject of its own token, system:serviceaccount:<namespace>:<name>. The
// token is the API server's, given by kubelet, so it is read unverified.
func (a *APIServer) serviceAccountName() (string, error) {
	token, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return "", fmt.Errorf("the node agent's ServiceAccount token: %w", err)
	}
	sub, err := unverifiedSubject(strings.TrimSpace(string(token)))
	if err != nil {
		return "", fmt.Errorf("the node agent's ServiceAccount token: %w", err)
	}
	ns, name, ok := strings.Cut(strings.TrimPrefix(sub, serviceAccountUserPrefix), ":")
	if !strings.HasPrefix(sub, serviceAccountUserPrefix) || !ok || ns != a.namespace || name == "" {
		return "", fmt.Errorf("the node agent's ServiceAccount token names %q, not a ServiceAccount of %s", sub, a.namespace)
	}
	return name, nil
}

// partialMetadata asks the API server for an object's metadata alone, as a
// PartialObjectMetadata; a server that cannot answers the whole object.
const partialMetadata = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1,application/json"

// SandboxLabels answers the labels of the Sandbox namespace/name, empty when
// the cluster has no such Sandbox. It is read from the API server's cache
// (resourceVersion 0), so it lags a change by as much as that cache does.
func (a *APIServer) SandboxLabels(ctx context.Context, namespace, name string) (map[string]string, error) {
	var out struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	path := "/apis/" + sandboxGroup + "/" + sandboxVersion + "/namespaces/" + url.PathEscape(namespace) + "/" + sandboxResource + "/" + url.PathEscape(name) + "?resourceVersion=0"
	err := a.doAccepting(ctx, http.MethodGet, path, partialMetadata, nil, &out)
	if status, ok := errors.AsType[*statusError](err); ok && status.code == http.StatusNotFound {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the Sandbox's labels: %w", err)
	}
	if out.Metadata.Labels == nil {
		return map[string]string{}, nil
	}
	return out.Metadata.Labels, nil
}

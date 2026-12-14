package singlehost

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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// callTimeout bounds one call to the signer or the Machine API.
const callTimeout = 10 * time.Second

// SocketSigner is the signer reached on its unix socket, as root reaches it on its host.
type SocketSigner struct{ Path string }

var _ Signer = SocketSigner{}

// Authorities reads GET /v1/ca, which needs no signature.
func (s SocketSigner) Authorities(ctx context.Context) (identity.Authorities, error) {
	var a identity.Authorities
	body, err := s.call(ctx, http.MethodGet, "/v1/ca", nil)
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return a, fmt.Errorf("the signer's authorities: %w", err)
	}
	return a, nil
}

// IssueCaller sends root's signed request for a caller's certificate.
func (s SocketSigner) IssueCaller(ctx context.Context, signed []byte) (identity.Issued, error) {
	var issued identity.Issued
	body, err := s.call(ctx, http.MethodPost, "/v1/caller-issue", signed)
	if err != nil {
		return issued, err
	}
	if err := json.Unmarshal(body, &issued); err != nil {
		return issued, fmt.Errorf("the signer's answer: %w", err)
	}
	return issued, nil
}

func (s SocketSigner) call(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	hc := &http.Client{Timeout: callTimeout, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.Path)
	}}}
	req, err := http.NewRequestWithContext(ctx, method, "http://naru-signer"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the signer at %s: %w", s.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the signer at %s refused (%s): %s", s.Path, resp.Status, strings.TrimSpace(string(answer)))
	}
	return answer, nil
}

// MachineAPIAnswers returns a Probe that lists the caller's Machines with its credential, whose
// files are under root, and trusts only the authority in its CA file. Where the caller has a
// gateway key, it also fails until GET .../gateway-keys lists that key, which the host's
// mvm-egress holds once it has read its key directory.
func MachineAPIAnswers(root string) func(ctx context.Context, c Caller) error {
	return func(ctx context.Context, c Caller) error {
		pair, err := tls.LoadX509KeyPair(filepath.Join(root, c.Certificate), filepath.Join(root, c.Key))
		if err != nil {
			return err
		}
		ca, err := os.ReadFile(filepath.Join(root, c.CA))
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return fmt.Errorf("%s holds no certificate", c.CA)
		}
		hc := &http.Client{Timeout: callTimeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, RootCAs: pool,
		}}}
		api, err := machineapi.New(c.MachineAPI, hc)
		if err != nil {
			return err
		}
		if _, err := api.Machines(ctx); err != nil || c.GatewayKey == "" {
			return err
		}
		return listsGatewayKey(ctx, api, filepath.Join(root, c.GatewayKey))
	}
}

// listsGatewayKey fails unless the Machine API api lists the gateway key whose public half is in
// file.
func listsGatewayKey(ctx context.Context, api *machineapi.Client, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	pub, err := sealed.ParsePublicKey(b)
	if err != nil {
		return fmt.Errorf("%s %w", file, err)
	}
	keys, err := api.GatewayKeys(ctx)
	if err != nil {
		return err
	}
	id := sealed.KeyID(pub)
	for _, k := range keys {
		if k.ID == id && bytes.Equal(k.PublicKey, pub) {
			return nil
		}
	}
	return fmt.Errorf("the Machine API does not list the gateway key %s yet", id)
}

// proxyHealth is the part of mvm-proxy's GET /healthz that tells a proxy forwarding on a table
// from one that has none, or one too old to forward on.
type proxyHealth struct {
	Revision int64 `json:"revision"`
	Expired  bool  `json:"expired"`
}

// ProxyForwards returns a ProxyProbe that asks the health of the mvm-proxy at addr, and fails
// until it forwards on a table, which hostd writes on its first pass.
func ProxyForwards(addr string) func(ctx context.Context) error {
	hc := &http.Client{Timeout: callTimeout}
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("mvm-proxy's health answered %s", resp.Status)
		}
		var h proxyHealth
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h); err != nil {
			return fmt.Errorf("mvm-proxy's health: %w", err)
		}
		switch {
		case h.Revision == 0:
			return errors.New("mvm-proxy has loaded no routes from hostd yet")
		case h.Expired:
			return fmt.Errorf("mvm-proxy's routes, revision %d, are older than its --route-max-age", h.Revision)
		}
		return nil
	}
}

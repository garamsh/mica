package nodeauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// serverSetup serves the node API on a loopback port with an X.509 source
// and the fake decision server, and answers a client as alice.
type serverSetup struct {
	server     *Server
	addr       string
	configPath string
	config     string
	pdp        *fakePDP
	servingCA  *testCA
	corp       *testCA
	certFile   string
	keyFile    string
}

func newServerSetup(t *testing.T) *serverSetup {
	t.Helper()
	dir := t.TempDir()
	s := &serverSetup{pdp: newFakePDP(t), servingCA: newTestCA(t, "serving"), corp: newTestCA(t, "corp")}
	_, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	s.certFile, s.keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	s.issueServing(t)
	secret := writeFile(t, dir, "secret", []byte("s3cret"))
	corpFile := writeFile(t, dir, "corp.pem", certPEM(s.corp.cert))
	s.config = fmt.Sprintf(`nodeAPI:
  tls: {certFile: %s, keyFile: %s}
  authentication:
    serviceAccount: {enabled: false}
    x509: [{name: corp, certificateAuthority: %s, username: {from: commonName, prefix: "corp:"}}]
  authorization:
    authzen:
      url: %s
      certificateAuthority: %s
      client: {oauth2: {tokenURL: %s/token, clientID: mica-node, clientSecretFile: %s}}
    cache: {allowTTL: 60s, denyTTL: 60s}
`, s.certFile, s.keyFile, corpFile, s.pdp.srv.URL, s.pdp.caFile, s.pdp.srv.URL, secret)
	s.configPath = writeFile(t, dir, "mica-node.yaml", []byte(s.config))

	log := slog.New(slog.DiscardHandler)
	shim, err := node.NewShim(filepath.Join(dir, "state.json"), node.Runtimes{}, log, 0)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	s.server, err = NewServer(t.Context(), Options{
		ConfigPath: s.configPath,
		NodeName:   "node-1",
		Shim:       shim,
		APIServer:  func() (*APIServer, error) { return api, nil },
		Log:        log,
	})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s.addr = lis.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.server.ServeListener(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	return s
}

// issueServing writes a new serving pair for 127.0.0.1 and answers its
// certificate.
func (s *serverSetup) issueServing(t *testing.T) *x509.Certificate {
	t.Helper()
	cert, key := s.servingCA.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "node-1"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	require.NoError(t, os.WriteFile(s.keyFile, keyPEM(t, key), 0o600))
	require.NoError(t, os.WriteFile(s.certFile, certPEM(cert), 0o600))
	return cert
}

// client answers an HTTPS client of the node API, presenting cert if given.
func (s *serverSetup) client(t *testing.T, version uint16, cert *x509.Certificate, key any) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(s.servingCA.cert)
	cfg := &tls.Config{RootCAs: roots, MinVersion: version, MaxVersion: version}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}}
	}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

func (s *serverSetup) wake(t *testing.T, c *http.Client) (*http.Response, nodeapi.Problem) {
	t.Helper()
	resp, err := c.Post("https://"+s.addr+"/v1/namespaces/team-a/sandboxes/ws-1/wake", "application/json", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	var p nodeapi.Problem
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&p))
	return resp, p
}

func TestServer_ServesTheNodeAPIOverTLS13WithClientCertificates(t *testing.T) {
	s := newServerSetup(t)
	alice, key := clientCert(t, s.corp, "alice")
	c := s.client(t, tls.VersionTLS13, alice, key)

	resp, p := s.wake(t, c)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "allowed, and the node runs no VM for the Sandbox")
	assert.Equal(t, nodeapi.ProblemSandboxNotFound.TypeURI(), p.Type)
	require.Len(t, s.pdp.asked, 1)
	assert.Equal(t, "corp:alice", s.pdp.asked[0].Subject.ID)
	assert.Equal(t, "x509", s.pdp.asked[0].Subject.Properties["source"])

	resp, p = s.wake(t, s.client(t, tls.VersionTLS13, nil, nil))
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, nodeapi.ProblemUnauthenticated.TypeURI(), p.Type)

	_, err := s.client(t, tls.VersionTLS12, alice, key).Post("https://"+s.addr+"/v1/namespaces/team-a/sandboxes/ws-1/wake", "application/json", nil)
	assert.Error(t, err, "TLS 1.2 is refused")
}

func TestServer_AConfigurationChangeEmptiesTheDecisionCache(t *testing.T) {
	s := newServerSetup(t)
	alice, key := clientCert(t, s.corp, "alice")
	c := s.client(t, tls.VersionTLS13, alice, key)

	resp, _ := s.wake(t, c)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	s.pdp.decision.Store(`false`)
	resp, _ = s.wake(t, c)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "the allow is cached")
	assert.Len(t, s.pdp.asked, 1)

	require.NoError(t, os.WriteFile(s.configPath, []byte(s.config+"# changed\n"), 0o600))
	s.server.reload(t.Context())
	resp, p := s.wake(t, c)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "the new configuration's cache holds nothing")
	assert.Equal(t, nodeapi.ProblemForbidden.TypeURI(), p.Type)
	assert.Len(t, s.pdp.asked, 2)
}

func TestServer_AUsedProofStaysUsedOverAReload(t *testing.T) {
	s := newServerSetup(t)
	issuer := newSigner(t, "sa")
	const clusterIssuer = "https://kubernetes.default.svc"
	_, api := newFakeAPIServer(t, clusterIssuer, issuer.public())
	s.server.api = api
	s.server.opts.Endpoint, s.server.proofs = "https://node:7443", dpop.NewFirstVerifier()
	withTokens := strings.Replace(s.config, "serviceAccount: {enabled: false}", "serviceAccount: {audiences: [node]}", 1)
	load := func(config string) {
		require.NoError(t, os.WriteFile(s.configPath, []byte(config), 0o600))
		s.server.reload(t.Context())
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	thumbprint, err := dpop.Thumbprint(&key.PublicKey)
	require.NoError(t, err)
	r := dpop.Request{Method: http.MethodGet, URL: "https://node/x", Token: issuer.sign(t, stdClaims(clusterIssuer, "system:serviceaccount:team-a:agent", "node", time.Minute), map[string]any{
		"cnf": map[string]any{"jkt": thumbprint}, "kubernetes.io": map[string]any{"namespace": "team-a", "serviceaccount": map[string]string{"name": "agent"}},
	})}
	proof, err := dpop.Sign(key, r)
	require.NoError(t, err)

	load(withTokens)
	_, err = s.server.VerifyToken(t.Context(), proof, r)
	require.NoError(t, err)
	before := s.server.current.Load()
	load(withTokens + "# changed\n")
	require.NotSame(t, before, s.server.current.Load())
	_, err = s.server.VerifyToken(t.Context(), proof, r)
	assert.ErrorContains(t, err, "used before")
}

func TestServer_AChangeOfSessionsHoldsFromTheNextStartAndIsLogged(t *testing.T) {
	s := newServerSetup(t)
	var logged bytes.Buffer
	opts := s.server.opts
	opts.Log = slog.New(slog.NewTextHandler(&logged, nil))
	server, err := NewServer(t.Context(), opts)
	require.NoError(t, err)
	load := func(config string) string {
		require.NoError(t, os.WriteFile(s.configPath, []byte(config), 0o600))
		logged.Reset()
		server.reload(t.Context())
		require.Contains(t, logged.String(), "configuration reloaded")
		return logged.String()
	}
	const warning = "nodeAPI.sessions changed, which holds from the next start"
	assert.Contains(t, load(s.config+"  sessions: {enabled: true}\n"), warning)
	assert.Nil(t, server.sessions)
	assert.Contains(t, load(s.config+"  sessions: {origins: [\"https://screen.example.com\"]}\n"), warning)
	assert.NotContains(t, load(s.config+"# as at the start\n"), warning)
}

func TestServer_IsServedAsItsCertificatesNamesAndItsEndpoint(t *testing.T) {
	s := newServerSetup(t)
	pair := s.server.current.Load().pair
	assert.True(t, s.server.servedAs(pair, "127.0.0.1"), "the certificate's")
	for _, host := range []string{"", "node", "127.0.0.2"} {
		assert.False(t, s.server.servedAs(pair, host), host)
	}
	s.server.opts.Endpoint = "https://Node:7443"
	assert.True(t, s.server.servedAs(pair, "node"), "the endpoint's")
	assert.False(t, s.server.servedAs(pair, "other"))
	assert.False(t, s.server.servedAs(pair, ""))
}

func TestServer_ABrokenConfigurationKeepsTheOldOne(t *testing.T) {
	s := newServerSetup(t)
	alice, key := clientCert(t, s.corp, "alice")
	require.NoError(t, os.WriteFile(s.configPath, []byte("nodeAPI: {}\n"), 0o600))
	s.server.reload(t.Context())
	resp, _ := s.wake(t, s.client(t, tls.VersionTLS13, alice, key))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestServer_ReloadsTheServingPairWhenItChanges(t *testing.T) {
	old := recheckEvery
	recheckEvery = 0
	t.Cleanup(func() { recheckEvery = old })
	s := newServerSetup(t)

	served := func() *x509.Certificate {
		roots := x509.NewCertPool()
		roots.AddCert(s.servingCA.cert)
		conn, err := tls.Dial("tcp", s.addr, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13})
		require.NoError(t, err)
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0]
	}
	first := served()
	renewed := s.issueServing(t)
	require.NotEqual(t, first.SerialNumber, renewed.SerialNumber)
	assert.Equal(t, renewed.SerialNumber, served().SerialNumber)
}

// signalledRuntime runs one command that goes on for ever, and counts its
// signals.
type signalledRuntime struct {
	v1alpha2.RuntimeServiceClient
	signals atomic.Int32
}

func (r *signalledRuntime) SignalExec(context.Context, *v1alpha2.SignalExecRequest, ...grpc.CallOption) (*v1alpha2.SignalExecResponse, error) {
	r.signals.Add(1)
	return &v1alpha2.SignalExecResponse{}, nil
}

func (r *signalledRuntime) ReadExecOutput(ctx context.Context, _ *v1alpha2.ReadExecOutputRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[v1alpha2.ReadExecOutputResponse], error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *signalledRuntime) InspectMachine(ctx context.Context, _ *v1alpha2.InspectMachineRequest, _ ...grpc.CallOption) (*v1alpha2.InspectMachineResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The server's stop ends the commands of the calls in progress, which it would
// wait for otherwise. The shim's own start signals the command once before.
func TestServer_ItsStopEndsTheCommandsOfItsCalls(t *testing.T) {
	rt := &signalledRuntime{}
	state := writeFile(t, t.TempDir(), "state.json", []byte(`{"version":2,"nextPid":1,"containers":{"pod-1":{"id":"pod-1","kind":"sandbox","sandboxId":"pod-1","handler":"mica-light","machineId":"pod-1","process":{"pid":1,"status":"running","stdio":{}}}},"callExecs":{"nodeapi-1":{"sandbox":"pod-1","signal":9}}}`))
	shim, err := node.NewShim(state, node.Runtimes{"mica-light": rt}, slog.New(slog.DiscardHandler), 0)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	require.Eventually(t, func() bool { return rt.signals.Load() == 1 }, 5*time.Second, 10*time.Millisecond, "the setup")
	s := newServerSetup(t)
	s.server.opts.Shim = shim
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.server.ServeListener(ctx, lis) }()

	stop()

	require.NoError(t, <-done)
	assert.Equal(t, int32(2), rt.signals.Load())
}

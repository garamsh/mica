//go:build e2e_real

package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// The model API of the test: a name the host's /etc/hosts answers, at an address of a network
// namespace of its own, since the gateway dials neither loopback nor an address of its host.
const (
	modelName      = "model.e2e.test"
	modelNamespace = "mica-e2e-model"
	modelNearEnd   = "10.201.0.1"
	modelAddress   = "10.201.0.2"
)

func ip(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("ip", args...).CombinedOutput()
	require.NoError(t, err, "ip %s: %s", strings.Join(args, " "), out)
}

// listenInNamespace listens at address inside the network namespace name. A socket stays in the
// namespace it was made in, so the thread that made it goes back.
func listenInNamespace(t *testing.T, name, address string) net.Listener {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	home, err := os.Open("/proc/thread-self/ns/net")
	require.NoError(t, err)
	defer home.Close()
	there, err := os.Open(filepath.Join("/var/run/netns", name))
	require.NoError(t, err)
	defer there.Close()
	require.NoError(t, unix.Setns(int(there.Fd()), unix.CLONE_NEWNET))
	listener, listenErr := net.Listen("tcp", address)
	require.NoError(t, unix.Setns(int(home.Fd()), unix.CLONE_NEWNET))
	require.NoError(t, listenErr)
	return listener
}

// startModelAPI serves a model API over TLS at modelName and returns the file of the certificate
// that signs it. It answers whether a request carried the provider's key.
func startModelAPI(t *testing.T) string {
	t.Helper()
	_ = exec.Command("ip", "netns", "del", modelNamespace).Run()
	ip(t, "netns", "add", modelNamespace)
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", modelNamespace).Run() })
	ip(t, "link", "add", "micamod0", "type", "veth", "peer", "name", "micamod1", "netns", modelNamespace)
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", "micamod0").Run() })
	ip(t, "addr", "add", modelNearEnd+"/30", "dev", "micamod0")
	ip(t, "link", "set", "micamod0", "up")
	ip(t, "-n", modelNamespace, "addr", "add", modelAddress+"/30", "dev", "micamod1")
	ip(t, "-n", modelNamespace, "link", "set", "micamod1", "up")

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: modelName}, DNSNames: []string{modelName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate := filepath.Join(t.TempDir(), "model.pem")
	require.NoError(t, os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"path":%q,"keyed":%t}`, r.URL.Path, r.Header.Get("X-Api-Key") == anthropicKey)
		}),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12},
	}
	listener := listenInNamespace(t, modelNamespace, modelAddress+":443")
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return certificate
}

// startGateway runs the gateway release go.mod pins, which trusts roots, and returns its control
// API.
func startGateway(t *testing.T, roots string) *egressapi.Client {
	t.Helper()
	program := os.Getenv("MICA_E2E_SLUICE")
	require.NotEmpty(t, program, "MICA_E2E_SLUICE names the gateway's binary")
	dir := t.TempDir()
	keys, state := filepath.Join(dir, "keys"), filepath.Join(dir, "state")
	require.NoError(t, os.Mkdir(keys, 0o700))
	require.NoError(t, os.Mkdir(state, 0o700))
	// A unix socket's path is short.
	runDir, err := os.MkdirTemp("", "sluice-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	socket := filepath.Join(runDir, "control.sock")

	var log bytes.Buffer
	cmd := exec.Command(program, "--control="+socket, "--keys="+keys, "--create-key", "--state="+state,
		fmt.Sprintf("--proxy-port=%d", gatewayProxyPort), fmt.Sprintf("--llm-port=%d", gatewayLLMPort))
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+roots)
	cmd.Stdout, cmd.Stderr = &log, &log
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("sluice:\n%s", log.String())
		}
	})
	client := egressapi.NewClient(socket)
	require.Eventually(t, func() bool {
		_, err := client.Health(context.Background())
		return err == nil
	}, 30*time.Second, 200*time.Millisecond, "the gateway answers")
	return client
}

// ADR 0229, the sandbox capabilities specification's EGR-13: under a policy that names a
// ModelProvider in routes and not its host in hosts, as a caller that knows only routes and hosts
// writes it, a model request at the LLM listener is answered by the model API with the provider's
// key, and the workspace does not reach the host itself. The table is the node agent's and the
// gateway is the pinned release, so a pin that wants the host among the hosts fails here.
func TestE2E_AModelIsReachedAtTheLLMListenerUnderAPolicyThatDoesNotNameItsHost(t *testing.T) {
	require.Zero(t, os.Geteuid(), "the test makes a network namespace")
	for _, a := range []string{egressListen.String(), vmAddress.String()} {
		ip(t, "addr", "add", a+"/32", "dev", "lo")
		t.Cleanup(func() { _ = exec.Command("ip", "addr", "del", a+"/32", "dev", "lo").Run() })
	}
	hosts, err := os.ReadFile("/etc/hosts")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.WriteFile("/etc/hosts", hosts, 0o644)) })
	require.NoError(t, os.WriteFile("/etc/hosts", append(bytes.Clone(hosts), "\n"+modelAddress+" "+modelName+"\n"...), 0o644))
	client := startGateway(t, startModelAPI(t))

	provider := anthropicProvider("anthropic", "anthropic-key")
	provider.Spec.Host = modelName
	providers := &fakeProviders{
		items:   []workspaceapi.ModelProvider{provider},
		secrets: map[string]Secret{"sluice/anthropic-key": {ResourceVersion: "1", Data: map[string][]byte{"key": []byte(anthropicKey)}}},
	}
	e, _, policies, _ := newEgressWith(t, "web", providers, testLog())
	policies.items[0].Spec = workspaceapi.EgressPolicySpec{Routes: []string{"anthropic"}, Hosts: []string{"example.org"}}
	e.gateway = client
	require.NoError(t, e.sync(t.Context()))

	workspace := &net.Dialer{LocalAddr: &net.TCPAddr{IP: vmAddress.AsSlice()}, Timeout: 10 * time.Second}
	caller := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: workspace.DialContext}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://%s:%d/llm/anthropic/v1/messages", egressListen, gatewayLLMPort),
		strings.NewReader(`{"model":"claude-opus-5-5","max_tokens":1,"messages":[]}`))
	require.NoError(t, err)
	request.Header.Set("X-Api-Key", workspaceapi.RoutePlaceholder("anthropic"))
	response, err := caller.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode, "%s", body)
	assert.JSONEq(t, `{"path":"/v1/messages","keyed":true}`, string(body))

	conn, err := workspace.DialContext(t.Context(), "tcp", fmt.Sprintf("%s:%d", egressListen, gatewayProxyPort))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", modelName, modelName)
	answer := make([]byte, 64)
	n, err := conn.Read(answer)
	require.NoError(t, err)
	assert.Contains(t, string(answer[:n]), " 403 ", "the model's host is not one the workspace reaches")
}

// The gateway's ports of the test, as the chart's values have them.
const (
	gatewayProxyPort = 3128
	gatewayLLMPort   = 3129
)

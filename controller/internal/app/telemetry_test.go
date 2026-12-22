package app_test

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
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/garamsh/mica/controller/internal/app"
	"github.com/garamsh/mica/controller/internal/webhook"
)

// catalogueRow is the start of a row of mica-controller's catalogue: the instrument's OpenTelemetry
// name and the name of its Prometheus family.
var catalogueRow = regexp.MustCompile("^\\| `([^`]+)` \\| `([^`]+)` \\|")

// catalogueHeading is the heading of mica-controller's catalogue in workspace.md.
const catalogueHeading = "### mica-controller's telemetry"

// catalogue reads the table under catalogueHeading, OpenTelemetry name to Prometheus name.
func catalogue(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "workspace.md"))
	require.NoError(t, err)
	out := map[string]string{}
	in := false
	for l := range strings.SplitSeq(string(b), "\n") {
		switch {
		case l == catalogueHeading:
			in = true
		case in && strings.HasPrefix(l, "#"):
			in = false
		case in:
			if m := catalogueRow.FindStringSubmatch(l); m != nil {
				out[m[1]] = m[2]
			}
		}
	}
	require.NotEmpty(t, out, "workspace.md has no table under %q", catalogueHeading)
	return out
}

// scrape reads the families addr serves at /metrics, name to their sample lines.
func scrape(t *testing.T, addr string) map[string][]string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(b))
	out := map[string][]string{}
	for l := range strings.SplitSeq(string(b), "\n") {
		if name, ok := strings.CutPrefix(l, "# TYPE "); ok {
			out[strings.Fields(name)[0]] = nil
			continue
		}
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		for family := range out {
			if strings.HasPrefix(l, family) {
				out[family] = append(out[family], l)
			}
		}
	}
	return out
}

// owned reports whether a family is one the catalogue covers: those of the webhook calls
// OpenTelemetry's HTTP instrumentation measures. controller-runtime's own families, the Go
// runtime's, the process's and target_info are not catalogued.
func owned(family string) bool {
	return strings.HasPrefix(family, "http_")
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// writeCertificate writes a self-signed certificate for 127.0.0.1 and its key into dir.
func writeCertificate(t *testing.T, dir string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mica-controller"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
}

// podReview is an AdmissionReview of a Pod's create; the Pod is of no MICA RuntimeClass, so the Pod
// webhook allows it without reading the cluster.
const podReview = `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
"uid":"1","kind":{"group":"","version":"v1","kind":"Pod"},"resource":{"group":"","version":"v1","resource":"pods"},
"namespace":"default","operation":"CREATE","userInfo":{},
"object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p","namespace":"default"},"spec":{"containers":[{"name":"c","image":"busybox"}]}}}}`

func TestTelemetry_TheServedFamiliesAreTheCatalogue(t *testing.T) {
	cfg := validConfig()
	cfg.CertDir = t.TempDir()
	writeCertificate(t, cfg.CertDir)
	cfg.WebhookHost = "127.0.0.1"
	cfg.WebhookPort = freePort(t)
	metricsAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	cfg.MetricsAddress = metricsAddr
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, &rest.Config{Host: "https://127.0.0.1:1"}, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("mica-controller did not stop")
		}
	})

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // the test's own self-signed certificate
	url := "https://" + net.JoinHostPort(cfg.WebhookHost, strconv.Itoa(cfg.WebhookPort)) + webhook.PodPath
	var answer string
	require.Eventually(t, func() bool {
		resp, err := client.Post(url, "application/json", bytes.NewBufferString(podReview))
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		answer = string(b)
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)
	assert.Contains(t, answer, `"allowed":true`)

	got := scrape(t, metricsAddr)
	var served []string
	for family := range got {
		if owned(family) {
			served = append(served, family)
		}
	}
	var listed []string
	for _, family := range catalogue(t) {
		listed = append(listed, family)
	}
	slices.Sort(served)
	slices.Sort(listed)
	assert.Equal(t, listed, served, "served families and workspace.md §%s differ", catalogueHeading)
	assert.True(t, slices.ContainsFunc(got["http_server_request_duration_seconds"], func(l string) bool {
		return strings.Contains(l, "_count{") && strings.Contains(l, `http_route="`+webhook.PodPath+`"`) &&
			strings.Contains(l, `http_response_status_code="200"`) && strings.Contains(l, `otel_scope_name="go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"`)
	}), "no webhook call is counted: %v", got["http_server_request_duration_seconds"])
	assert.Contains(t, got, "controller_runtime_webhook_requests_total", "controller-runtime's own families are served beside")
}

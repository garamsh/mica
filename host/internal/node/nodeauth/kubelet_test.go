package nodeauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/host/internal/node"
)

// authority issues the certificates of a test cluster.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
	n    int64
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &authority{cert: cert, key: key, pem: certPEM(cert), n: 1}
}

// issue answers the certificate and key PEM of subject cn, for a server too.
func (a *authority) issue(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	a.n++
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(a.n), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// nodeAuthorizedAPI is an API server that asks for a client certificate and
// allows the identity system:node:<name> to read only the Secrets in
// bound[<name>], as the Node authorizer does; it records the identity of each
// call.
type nodeAuthorizedAPI struct {
	mu      sync.Mutex
	bound   map[string][]string
	held    map[string]string
	callers []string
}

func serveNodeAuthorizer(t *testing.T, ca *authority, api *nodeAuthorizedAPI) *httptest.Server {
	t.Helper()
	certPEM, keyPEM := ca.issue(t, "localhost")
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := r.TLS.PeerCertificates[0].Subject.CommonName
		api.mu.Lock()
		api.callers = append(api.callers, caller)
		defer api.mu.Unlock()
		const prefix = "system:node:"
		var nodeName string
		if len(caller) > len(prefix) && caller[:len(prefix)] == prefix {
			nodeName = caller[len(prefix):]
		}
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) != 7 || parts[5] != "secrets" {
			http.NotFound(w, r)
			return
		}
		key := parts[4] + "/" + parts[6]
		allowed := false
		for _, b := range api.bound[nodeName] {
			allowed = allowed || b == key
		}
		if !allowed {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		data, ok := api.held[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, data)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// writeKubeconfig writes a kubelet's kubeconfig in dir that names the server
// and the client certificate and key files in it.
func writeKubeconfig(t *testing.T, dir string, srv *httptest.Server, ca *authority) string {
	t.Helper()
	writeFile(t, dir, "ca.crt", ca.pem)
	cfg := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: default
clusters:
- name: c
  cluster:
    server: %s
    certificate-authority: ca.crt
users:
- name: kubelet
  user:
    client-certificate: %s
    client-key: %s
contexts:
- name: default
  context: {cluster: c, user: kubelet}
`, srv.URL, filepath.Join(dir, "kubelet-client-current.pem"), filepath.Join(dir, "kubelet-client-current.pem"))
	return writeFile(t, dir, "kubeconfig", []byte(cfg))
}

func writeClientPair(t *testing.T, dir string, ca *authority, cn string) {
	t.Helper()
	c, k := ca.issue(t, cn)
	writeFile(t, dir, "kubelet-client-current.pem", append(c, k...))
}

const pullSecretJSON = `{"metadata":{"name":"pull"},"type":"kubernetes.io/dockerconfigjson","data":{".dockerconfigjson":"eyJhdXRocyI6e319"}}`

// The kubelet's identity reads the Secrets that Pods bound to its node refer
// to and no other: a Secret of the cluster that none of them names is refused,
// though it is held.
func TestKubeletAPI_ReadsOnlyTheSecretsOfPodsBoundToItsNode(t *testing.T) {
	ca := newAuthority(t)
	api := &nodeAuthorizedAPI{
		bound: map[string][]string{"n1": {"team-a/pull"}, "n2": {"team-a/other"}},
		held:  map[string]string{"team-a/pull": pullSecretJSON, "team-a/other": pullSecretJSON, "garam/prod": pullSecretJSON},
	}
	srv := serveNodeAuthorizer(t, ca, api)
	dir := t.TempDir()
	writeClientPair(t, dir, ca, "system:node:n1")
	kubelet, err := NewKubeletAPI(writeKubeconfig(t, dir, srv, ca))
	require.NoError(t, err)

	secret, err := kubelet.PullSecret(t.Context(), "team-a", "pull")
	require.NoError(t, err, "the control: a Secret of a Pod bound to the node is read")
	assert.Equal(t, corev1.SecretTypeDockerConfigJson, secret.Type)
	assert.Equal(t, `{"auths":{}}`, string(secret.Data[corev1.DockerConfigJsonKey]), "the data is decoded")

	_, err = kubelet.PullSecret(t.Context(), "garam", "prod")
	require.Error(t, err, "a Secret no Pod on this node names is refused")
	assert.NotErrorIs(t, err, node.ErrPullSecretNotFound, "forbidden is not absent")
	_, err = kubelet.PullSecret(t.Context(), "team-a", "other")
	require.Error(t, err, "another node's Secret is refused")

	api.bound["n1"] = append(api.bound["n1"], "team-a/absent")
	_, err = kubelet.PullSecret(t.Context(), "team-a", "absent")
	assert.ErrorIs(t, err, node.ErrPullSecretNotFound, "a Secret allowed and not held is absent")
	assert.Equal(t, "system:node:n1", api.callers[0])
}

// The kubelet rotates its client certificate in place; the next call is made
// with the new one.
func TestKubeletAPI_PresentsTheCertificateTheKubeletRotatedTo(t *testing.T) {
	ca := newAuthority(t)
	api := &nodeAuthorizedAPI{bound: map[string][]string{"n1": {"team-a/pull"}}, held: map[string]string{"team-a/pull": pullSecretJSON}}
	srv := serveNodeAuthorizer(t, ca, api)
	dir := t.TempDir()
	writeClientPair(t, dir, ca, "system:node:n1")
	kubelet, err := NewKubeletAPI(writeKubeconfig(t, dir, srv, ca))
	require.NoError(t, err)
	_, err = kubelet.PullSecret(t.Context(), "team-a", "pull")
	require.NoError(t, err)

	writeClientPair(t, dir, ca, "system:node:n9")
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "kubelet-client-current.pem"), later, later))
	kubelet.client.CloseIdleConnections()
	_, err = kubelet.PullSecret(t.Context(), "team-a", "pull")
	require.Error(t, err, "the new identity is n9, whose Pods bind no such Secret")
	assert.Equal(t, []string{"system:node:n1", "system:node:n9"}, api.callers[len(api.callers)-2:])
}

// A kubelet kubeconfig that is absent is an error wrapping os.ErrNotExist, for
// the caller to refuse credentialed pulls with.
func TestKubeletAPI_AnAbsentKubeconfigIsNotExist(t *testing.T) {
	_, err := NewKubeletAPI(filepath.Join(t.TempDir(), "kubeconfig"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// A node agent started before the kubelet's kubeconfig exists refuses a
// credentialed pull's read with node.ErrNoPullIdentity, and reads the Secret
// as the kubelet at the next read once the file is there, with no restart.
func TestLazyKubeletAPI_FindsAKubeconfigThatAppearsAfterStart(t *testing.T) {
	ca := newAuthority(t)
	api := &nodeAuthorizedAPI{bound: map[string][]string{"n1": {"team-a/pull"}}, held: map[string]string{"team-a/pull": pullSecretJSON}}
	srv := serveNodeAuthorizer(t, ca, api)
	dir := t.TempDir()
	lazy := NewLazyKubeletAPI(filepath.Join(dir, "kubeconfig"), slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, err := lazy.PullSecret(t.Context(), "team-a", "pull")
	require.ErrorIs(t, err, node.ErrNoPullIdentity, "no kubeconfig yet")
	assert.Empty(t, api.callers, "nothing is read as anything else")
	_, err = lazy.PullSecret(t.Context(), "team-a", "pull")
	require.ErrorIs(t, err, node.ErrNoPullIdentity, "and still none")

	writeClientPair(t, dir, ca, "system:node:n1")
	writeKubeconfig(t, dir, srv, ca)
	secret, err := lazy.PullSecret(t.Context(), "team-a", "pull")
	require.NoError(t, err, "the kubeconfig that appeared is found")
	assert.Equal(t, corev1.SecretTypeDockerConfigJson, secret.Type)
	assert.Equal(t, []string{"system:node:n1"}, api.callers)
}

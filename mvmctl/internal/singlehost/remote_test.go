package singlehost_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
	"github.com/garamsh/mvmd/mvmctl/internal/singlehost"
)

func TestSocketSigner_ReadsTheAuthoritiesAndSendsRootsRequestOnTheSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "signer")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var got []byte
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/ca":
			_ = json.NewEncoder(w).Encode(identity.Authorities{Host: []byte("host"), Operator: []byte("operator")})
		case "POST /v1/caller-issue":
			got, _ = io.ReadAll(r.Body)
			if string(got) == "refuse" {
				http.Error(w, "not root", http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(identity.Issued{Certificate: []byte("cert"), Serial: "ab"})
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	s := singlehost.SocketSigner{Path: socket}
	auth, err := s.Authorities(context.Background())
	require.NoError(t, err)
	assert.Equal(t, identity.Authorities{Host: []byte("host"), Operator: []byte("operator")}, auth)
	issued, err := s.IssueCaller(context.Background(), []byte("signed"))
	require.NoError(t, err)
	assert.Equal(t, identity.Issued{Certificate: []byte("cert"), Serial: "ab"}, issued)
	assert.Equal(t, "signed", string(got))
	_, err = s.IssueCaller(context.Background(), []byte("refuse"))
	require.ErrorContains(t, err, "refused (403 Forbidden): not root")
}

// machineAPI serves handler as a Machine API over mutual TLS, with the files of the caller garam
// under a root of their own: its certificate, its key, the authority the server's certificate
// chains to, and another authority under /other.
func machineAPI(t *testing.T, handler http.HandlerFunc) (string, singlehost.Caller) {
	t.Helper()
	hostAuth, operator := newAuthority(t, "host"), newAuthority(t, "operator")
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serverCert := hostAuth.issue(t, "localhost", identity.RoleHost, &serverKey.PublicKey, time.Now().Add(time.Hour), x509.ExtKeyUsageServerAuth)
	clients := x509.NewCertPool()
	clients.AddCert(operator.cert)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: clients, MinVersion: tls.VersionTLS13,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	root := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	caller := operator.issue(t, "garam", identity.RoleCaller, &key.PublicKey, time.Now().Add(time.Hour), x509.ExtKeyUsageClientAuth)
	files := map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caller.Raw}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		"ca.crt":  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hostAuth.cert.Raw}),
		"other":   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: operator.cert.Raw}),
	}
	for name, b := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), b, 0o600))
	}
	return root, singlehost.Caller{Name: "garam", MachineAPI: srv.URL, Certificate: "/tls.crt", Key: "/tls.key", CA: "/ca.crt"}
}

func TestMachineAPIAnswers_ListsTheCallersMachinesTrustingOnlyItsCAFile(t *testing.T) {
	var asked string
	root, c := machineAPI(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.TLS.PeerCertificates[0].Subject.CommonName + " " + r.URL.Path
		_, _ = w.Write([]byte(`{"machines":[],"cursor":"0"}`))
	})
	probe := singlehost.MachineAPIAnswers(root)
	require.NoError(t, probe(context.Background(), c))
	assert.Equal(t, "garam /machines/v1alpha1/machines", asked)

	c.CA = "/other"
	require.ErrorContains(t, probe(context.Background(), c), "certificate signed by unknown authority", "a server the CA file does not name is refused")
}

func TestMachineAPIAnswers_FailsUntilTheMachineAPIListsTheCallersGatewayKey(t *testing.T) {
	_, key := x25519PEM(t)
	pub := key.PublicKey().Bytes()
	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	var listed []machineapi.GatewayKey
	root, c := machineAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == machineapi.PathPrefix+"gateway-keys" {
			_ = json.NewEncoder(w).Encode(machineapi.GatewayKeyList{Keys: listed})
			return
		}
		_, _ = w.Write([]byte(`{"machines":[],"cursor":"0"}`))
	})
	der, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "gateway-key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o644))
	c.GatewayKey = "/gateway-key.pem"
	probe := singlehost.MachineAPIAnswers(root)

	listed = []machineapi.GatewayKey{machineapi.NewGatewayKey(other.PublicKey().Bytes())}
	require.ErrorContains(t, probe(context.Background(), c), "the Machine API does not list the gateway key "+sealed.KeyID(pub)+" yet")
	forged := machineapi.NewGatewayKey(other.PublicKey().Bytes())
	forged.ID = sealed.KeyID(pub)
	listed = []machineapi.GatewayKey{forged}
	require.Error(t, probe(context.Background(), c), "a key listed under the caller's key's ID is not the caller's key")

	listed = []machineapi.GatewayKey{machineapi.NewGatewayKey(other.PublicKey().Bytes()), machineapi.NewGatewayKey(pub)}
	require.NoError(t, probe(context.Background(), c), "control: the probe passes once the key is listed")
}

func TestProxyForwards_FailsUntilTheProxyForwardsOnATableYoungEnough(t *testing.T) {
	var answer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "GET /healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	probe := singlehost.ProxyForwards(srv.Listener.Addr().String())

	answer = `{"revision":0,"expired":true}`
	require.ErrorContains(t, probe(context.Background()), "has loaded no routes from hostd yet")
	answer = `{"revision":4,"receivedAt":"2026-12-12T00:00:00Z","expired":true}`
	require.ErrorContains(t, probe(context.Background()), "revision 4, are older than its --route-max-age")
	answer = `{"revision":4,"receivedAt":"2026-12-12T00:00:00Z","expired":false}`
	require.NoError(t, probe(context.Background()), "a proxy forwarding on a young table answers")

	srv.Close()
	require.Error(t, probe(context.Background()), "a proxy that does not answer fails")
}

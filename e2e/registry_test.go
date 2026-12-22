//go:build e2e_real

package e2e_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	configType   = "application/vnd.oci.image.config.v1+json"
	gzipLayer    = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// registry is the fixture registry the test serves: an OCI distribution endpoint, over TLS, for
// the manifests and blobs of the images the test publishes. It answers by digest only, which is
// all micad asks.
type registry struct {
	// host is the address images are named under, such as 127.0.0.1:41233.
	host string
	// caFile is the PEM file of the certificate authority that signed the endpoint's certificate;
	// a daemon started with SSL_CERT_FILE naming it trusts this registry and no other.
	caFile string

	mu    sync.Mutex
	blobs map[string]served
	// accepted is the one username and password the registry serves manifests and blobs to; nil
	// serves anyone.
	accepted *basicCredential
	stats    authStats
}

type basicCredential struct{ user, password string }

// authStats counts what the registry did with the requests for manifests and blobs while it
// required a credential.
type authStats struct {
	// Challenged is the requests that carried no credential.
	Challenged int
	// Refused is the requests that carried a credential the registry did not accept.
	Refused int
	// Accepted is the requests that carried the accepted credential.
	Accepted int
}

// requireBasic makes the registry answer 401 to a request for a manifest or a blob that does not
// carry this username and password in basic authentication, replacing any credential it accepted
// before. The registry never logs or answers with either value.
func (r *registry) requireBasic(user, password string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accepted = &basicCredential{user: user, password: password}
}

// authStats is what the registry has counted since it began requiring a credential.
func (r *registry) authStats() authStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// authorized reports whether the request may read a manifest or a blob, and counts it.
func (r *registry) authorized(req *http.Request) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accepted == nil {
		return true
	}
	user, password, ok := req.BasicAuth()
	switch {
	case !ok:
		r.stats.Challenged++
	case user != r.accepted.user || password != r.accepted.password:
		r.stats.Refused++
	default:
		r.stats.Accepted++
		return true
	}
	return false
}

type served struct {
	mediaType string
	body      []byte
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// startRegistry serves the fixture registry on the loopback until the test ends. The directory
// holds the certificate authority's file, which the daemon reads.
func startRegistry(t *testing.T, dir string) *registry {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "micad e2e registry CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}, ca, &leafKey.PublicKey, caKey)
	require.NoError(t, err)

	caFile := filepath.Join(dir, "registry-ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644))

	r := &registry{caFile: caFile, blobs: map[string]served{}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(r.serve))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	r.host = strings.TrimPrefix(server.URL, "https://")
	return r
}

// serve answers the two routes of the distribution specification micad reads by digest, and the
// version check.
func (r *registry) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "read-only registry", http.StatusMethodNotAllowed)
		return
	}
	if req.URL.Path == "/v2/" {
		w.WriteHeader(http.StatusOK)
		return
	}
	rest, ok := strings.CutPrefix(req.URL.Path, "/v2/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	if !r.authorized(req) {
		w.Header().Set("WWW-Authenticate", `Basic realm="e2e registry"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var digest string
	for _, route := range []string{"/manifests/", "/blobs/"} {
		if i := strings.LastIndex(rest, route); i >= 0 {
			digest = rest[i+len(route):]
			break
		}
	}
	r.mu.Lock()
	blob, found := r.blobs[digest]
	r.mu.Unlock()
	if !found {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", blob.mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(blob.body)))
	w.Header().Set("Docker-Content-Digest", digest)
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_, _ = w.Write(blob.body)
	}
}

func (r *registry) put(mediaType string, body []byte) (digest string, size int) {
	digest = sha256Digest(body)
	r.mu.Lock()
	r.blobs[digest] = served{mediaType: mediaType, body: body}
	r.mu.Unlock()
	return digest, len(body)
}

// ref names a published image the way a PullImage request does.
type ref struct {
	Repository string
	Digest     string
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int    `json:"size"`
}

// publish serves an image of the layers, given as uncompressed tar archives lowest first, as one
// OCI image manifest in the repository named by name, with each layer gzip-compressed, and
// returns the reference to pull. The entrypoint is the image's.
func (r *registry) publish(name string, entrypoint []string, layers ...[]byte) ref {
	return r.publishAs(name, "", entrypoint, layers...)
}

// publishAs is publish for an image whose configuration names a user, in the OCI form.
func (r *registry) publishAs(name, user string, entrypoint []string, layers ...[]byte) ref {
	return r.publishConfigured(name, user, "", entrypoint, layers...)
}

// publishConfigured is publishAs for an image whose configuration also names a working directory.
func (r *registry) publishConfigured(name, user, workingDir string, entrypoint []string, layers ...[]byte) ref {
	return r.publishImage(name, imageConfig{Entrypoint: entrypoint, User: user, WorkingDir: workingDir}, layers...)
}

// The Docker image manifest v2 schema 2 media types of a manifest, a config and a gzip-compressed
// layer, and the media type of a Docker image manifest schema 1, which a pull refuses (ADR 0078).
const (
	dockerManifestType = "application/vnd.docker.distribution.manifest.v2+json"
	dockerConfigType   = "application/vnd.docker.container.image.v1+json"
	dockerGzipLayer    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	schema1Type        = "application/vnd.docker.distribution.manifest.v1+prettyjws"
)

// imageConfig is what an image's configuration sets, and whether the registry serves the image
// as a Docker image manifest v2 schema 2 in place of an OCI one.
type imageConfig struct {
	Entrypoint []string
	User       string
	WorkingDir string
	// Env is the configuration's environment, each entry NAME=value.
	Env    []string
	Docker bool
}

// publishImage serves an image of the layers, given as uncompressed tar archives lowest first,
// with the configuration, in the repository named by name, each layer gzip-compressed, and
// returns the reference to pull.
func (r *registry) publishImage(name string, config imageConfig, layers ...[]byte) ref {
	mType, cType, lType := manifestType, configType, gzipLayer
	if config.Docker {
		mType, cType, lType = dockerManifestType, dockerConfigType, dockerGzipLayer
	}
	var manifestLayers []descriptor
	var diffIDs []string
	for _, tarball := range layers {
		diffIDs = append(diffIDs, sha256Digest(tarball))
		digest, size := r.put(lType, gzipped(tarball))
		manifestLayers = append(manifestLayers, descriptor{MediaType: lType, Digest: digest, Size: size})
	}
	run := map[string]any{"Entrypoint": config.Entrypoint, "User": config.User, "WorkingDir": config.WorkingDir}
	if len(config.Env) > 0 {
		run["Env"] = config.Env
	}
	cfg, err := json.Marshal(map[string]any{
		"architecture": goArch(),
		"os":           "linux",
		"config":       run,
		"rootfs":       map[string]any{"type": "layers", "diff_ids": diffIDs},
	})
	if err != nil {
		panic(fmt.Sprintf("marshal a literal: %v", err))
	}
	cfgDigest, cfgSize := r.put(cType, cfg)
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     mType,
		"config":        descriptor{MediaType: cType, Digest: cfgDigest, Size: cfgSize},
		"layers":        manifestLayers,
	})
	if err != nil {
		panic(fmt.Sprintf("marshal a literal: %v", err))
	}
	digest, _ := r.put(mType, manifest)
	return ref{Repository: r.host + "/e2e/" + name, Digest: digest}
}

// publishSchema1 serves a Docker image manifest schema 1 in the repository named by name, as a
// registry that still holds one does, and returns the reference to pull. Its one layer is the
// tar archive, gzip-compressed.
func (r *registry) publishSchema1(name string, tarball []byte) ref {
	digest, _ := r.put(dockerGzipLayer, gzipped(tarball))
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"name":          "e2e/" + name,
		"tag":           "latest",
		"architecture":  goArch(),
		"fsLayers":      []map[string]string{{"blobSum": digest}},
		"history":       []map[string]string{{"v1Compatibility": `{"id":"e2e"}`}},
	})
	if err != nil {
		panic(fmt.Sprintf("marshal a literal: %v", err))
	}
	manifestDigest, _ := r.put(schema1Type, manifest)
	return ref{Repository: r.host + "/e2e/" + name, Digest: manifestDigest}
}

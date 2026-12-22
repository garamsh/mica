package oci_test

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mica/controller/internal/imagecheck"
	"github.com/garamsh/mica/controller/internal/imagecheck/oci"
	"github.com/garamsh/mica/lib/trust"
)

const (
	user     = "robot"
	password = "s3cret"
)

// testRegistry is an in-memory OCI registry with the referrers API, served over TLS behind basic
// authentication.
type testRegistry struct {
	server *httptest.Server
	host   string
}

func newTestRegistry(t *testing.T) testRegistry {
	t.Helper()
	inner := registry.New(registry.WithReferrersSupport(true), registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return testRegistry{server: srv, host: strings.TrimPrefix(srv.URL, "https://")}
}

func (r testRegistry) repository(t *testing.T, name string) *remote.Repository {
	t.Helper()
	repo, err := remote.NewRepository(r.host + "/" + name)
	require.NoError(t, err)
	repo.Client = &auth.Client{Client: r.server.Client(), Credential: auth.StaticCredential(r.host, auth.Credential{Username: user, Password: password})}
	return repo
}

func (r testRegistry) credentials(t *testing.T) imagecheck.Credentials {
	t.Helper()
	var creds imagecheck.Credentials
	require.NoError(t, creds.Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pull"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(
			`{"auths":{"` + r.host + `":{"username":"` + user + `","password":"` + password + `"}}}`)},
	}))
	return creds
}

// pushImage pushes a manifest of the artifact type application/vnd.example tagged 1.
func pushImage(t *testing.T, repo *remote.Repository) ocispec.Descriptor {
	t.Helper()
	ctx := context.Background()
	desc, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, "application/vnd.example", oras.PackManifestOptions{})
	require.NoError(t, err)
	require.NoError(t, repo.Tag(ctx, desc, "1"))
	return desc
}

// pushReferrer pushes a manifest of artifactType referring to subject, with one layer of
// layerType holding data. Its config's media type is artifactType too, because the in-memory
// registry lists a referrer's artifact type from its config alone.
func pushReferrer(t *testing.T, repo *remote.Repository, subject ocispec.Descriptor, artifactType, layerType string, data []byte) ocispec.Descriptor {
	t.Helper()
	ctx := context.Background()
	blob := content.NewDescriptorFromBytes(layerType, data)
	require.NoError(t, repo.Push(ctx, blob, io.NopCloser(bytes.NewReader(data))))
	config := content.NewDescriptorFromBytes(artifactType, []byte("{}"))
	exists, err := repo.Exists(ctx, config)
	require.NoError(t, err)
	if !exists {
		require.NoError(t, repo.Push(ctx, config, io.NopCloser(bytes.NewReader([]byte("{}")))))
	}
	desc, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, artifactType, oras.PackManifestOptions{
		Subject:          &subject,
		Layers:           []ocispec.Descriptor{blob},
		ConfigDescriptor: &config,
	})
	require.NoError(t, err)
	return desc
}

func reference(t *testing.T, image string) imagecheck.Reference {
	t.Helper()
	ref, err := imagecheck.ParseReference(image)
	require.NoError(t, err)
	return ref
}

func TestInspect_ResolvesATagAndReadsItsSignaturesAndSBOM(t *testing.T) {
	reg := newTestRegistry(t)
	repo := reg.repository(t, "team/bot")
	subject := pushImage(t, repo)
	pushReferrer(t, repo, subject, trust.MediaTypeSigstoreBundle, trust.MediaTypeSigstoreBundle, []byte(`{"bundle":1}`))
	pushReferrer(t, repo, subject, "application/vnd.cncf.notary.signature", trust.MediaTypeNotationJWS, []byte(`{"jws":1}`))
	sbom := pushReferrer(t, repo, subject, "application/spdx+json", "application/spdx+json", []byte(`{"spdxVersion":"SPDX-2.3"}`))
	pushReferrer(t, repo, subject, "application/vnd.example.other", "application/octet-stream", []byte("other"))

	a, err := oci.New(reg.server.Client()).Inspect(context.Background(), reference(t, reg.host+"/team/bot:1"), reg.credentials(t))

	require.NoError(t, err)
	assert.Equal(t, subject.Digest.String(), a.Digest)
	assert.ElementsMatch(t, []trust.Signature{
		{MediaType: trust.MediaTypeSigstoreBundle, Content: []byte(`{"bundle":1}`)},
		{MediaType: trust.MediaTypeNotationJWS, Content: []byte(`{"jws":1}`)},
	}, a.Signatures)
	assert.Equal(t, reg.host+"/team/bot@"+sbom.Digest.String(), a.SBOM)
}

func TestInspect_ReadsAnImageByItsDigest(t *testing.T) {
	reg := newTestRegistry(t)
	subject := pushImage(t, reg.repository(t, "bot"))

	a, err := oci.New(reg.server.Client()).Inspect(context.Background(), reference(t, reg.host+"/bot@"+subject.Digest.String()), reg.credentials(t))

	require.NoError(t, err)
	assert.Equal(t, subject.Digest.String(), a.Digest)
	assert.Empty(t, a.Signatures)
	assert.Empty(t, a.SBOM)
}

func TestInspect_FailsWithoutThePullSecretsCredentials(t *testing.T) {
	reg := newTestRegistry(t)
	pushImage(t, reg.repository(t, "bot"))

	_, err := oci.New(reg.server.Client()).Inspect(context.Background(), reference(t, reg.host+"/bot:1"), imagecheck.Credentials{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "credential not found")
}

func TestInspect_FailsOnAMissingTag(t *testing.T) {
	reg := newTestRegistry(t)
	pushImage(t, reg.repository(t, "bot"))

	_, err := oci.New(reg.server.Client()).Inspect(context.Background(), reference(t, reg.host+"/bot:2"), reg.credentials(t))

	require.Error(t, err)
	assert.NotContains(t, err.Error(), password)
}

//go:build envtest_real

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mvmd/controller/internal/imagecheck/signtest"
	"github.com/garamsh/mvmd/controller/internal/webhook"
	"github.com/garamsh/mvmd/lib/trust"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// imageRegistry is an in-memory OCI registry with the referrers API, served over TLS, and the
// PEM file of its certificate.
type imageRegistry struct {
	host   string
	caFile string
	server *httptest.Server
}

func startRegistry(t *testing.T) imageRegistry {
	t.Helper()
	srv := httptest.NewTLSServer(registry.New(registry.WithReferrersSupport(true), registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	caFile := filepath.Join(t.TempDir(), "registry-ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	return imageRegistry{host: strings.TrimPrefix(srv.URL, "https://"), caFile: caFile, server: srv}
}

// push pushes repo:1 and returns its digest; with key it also pushes a Sigstore bundle of key over
// the manifest as its referrer, and with sbom an SPDX document referring to it.
func (r imageRegistry) push(t *testing.T, repoName string, key *signtest.Key, sbom bool) (digest, sbomRef string) {
	t.Helper()
	ctx := context.Background()
	repo, err := remote.NewRepository(r.host + "/" + repoName)
	require.NoError(t, err)
	repo.Client = r.server.Client()
	subject, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, "application/vnd.example", oras.PackManifestOptions{
		ManifestAnnotations: map[string]string{"repo": repoName},
	})
	require.NoError(t, err)
	require.NoError(t, repo.Tag(ctx, subject, "1"))
	if key != nil {
		manifest, err := content.FetchAll(ctx, repo, subject)
		require.NoError(t, err)
		pushReferrer(t, repo, subject, trust.MediaTypeSigstoreBundle, key.Bundle(t, manifest))
	}
	if sbom {
		d := pushReferrer(t, repo, subject, "application/spdx+json", []byte(`{"spdxVersion":"SPDX-2.3"}`))
		sbomRef = r.host + "/" + repoName + "@" + d.Digest.String()
	}
	return subject.Digest.String(), sbomRef
}

// pushReferrer pushes a manifest of artifactType over subject whose one layer, of the same media
// type, holds data. Its config carries the media type too, because the in-memory registry lists a
// referrer's artifact type from its config alone.
func pushReferrer(t *testing.T, repo *remote.Repository, subject ocispec.Descriptor, artifactType string, data []byte) ocispec.Descriptor {
	t.Helper()
	ctx := context.Background()
	layer := content.NewDescriptorFromBytes(artifactType, data)
	require.NoError(t, repo.Push(ctx, layer, io.NopCloser(bytes.NewReader(data))))
	config := content.NewDescriptorFromBytes(artifactType, []byte("{}"))
	exists, err := repo.Exists(ctx, config)
	require.NoError(t, err)
	if !exists {
		require.NoError(t, repo.Push(ctx, config, io.NopCloser(bytes.NewReader([]byte("{}")))))
	}
	d, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, artifactType, oras.PackManifestOptions{
		Subject: &subject, Layers: []ocispec.Descriptor{layer}, ConfigDescriptor: &config,
	})
	require.NoError(t, err)
	return d
}

func setTrustPolicy(t *testing.T, c client.Client, required bool, key signtest.Key) {
	t.Helper()
	ctx := context.Background()
	p := &workspaceapi.TrustPolicy{ObjectMeta: metav1.ObjectMeta{Name: workspaceapi.TrustPolicyName}}
	err := c.Get(ctx, client.ObjectKeyFromObject(p), p)
	if apierrors.IsNotFound(err) {
		p.Spec = workspaceapi.TrustPolicySpec{RequireSignature: required, Cosign: workspaceapi.CosignTrust{PublicKeys: []string{key.PEM}}}
		require.NoError(t, c.Create(ctx, p))
		return
	}
	require.NoError(t, err)
	p.Spec.RequireSignature = required
	require.NoError(t, c.Update(ctx, p))
}

func TestWebhooks_ImageSignatures(t *testing.T) {
	reg := startRegistry(t)
	c := startCluster(t, 0, reg.caFile)
	ctx := context.Background()
	trusted, stranger := signtest.NewKey(t), signtest.NewKey(t)
	signedDigest, sbomRef := reg.push(t, "team/bot", &trusted, true)
	reg.push(t, "team/stranger", &stranger, false)
	reg.push(t, "team/bare", nil, false)
	unreachable := "127.0.0.1:1/team/bot:1"
	n := 0
	create := func(image string) (*corev1.Pod, error) {
		n++
		p := pod("team-a", "image-"+strconv.Itoa(n), "mvmd-light", func(spec *corev1.PodSpec) { spec.Containers[0].Image = image })
		return p, c.Create(ctx, p)
	}

	t.Run("with no TrustPolicy every image is allowed and none is pinned", func(t *testing.T) {
		p, err := create(reg.host + "/team/bot:1")

		require.NoError(t, err)
		assert.Equal(t, reg.host+"/team/bot:1", p.Spec.Containers[0].Image)
		var sboms map[string]string
		require.NoError(t, json.Unmarshal([]byte(p.Annotations[webhook.AnnotationSBOM]), &sboms))
		assert.Equal(t, map[string]string{"main": sbomRef}, sboms)
	})

	setTrustPolicy(t, c, false, trusted)
	t.Run("not required", func(t *testing.T) {
		p, err := create(reg.host + "/team/bot:1")
		require.NoError(t, err)
		assert.Equal(t, reg.host+"/team/bot:1@"+signedDigest, p.Spec.Containers[0].Image, "a signed tag is pinned")

		for _, image := range []string{reg.host + "/team/stranger:1", reg.host + "/team/bare:1", unreachable} {
			_, err := create(image)
			assert.NoError(t, err, image)
		}
	})

	setTrustPolicy(t, c, true, trusted)
	t.Run("required", func(t *testing.T) {
		p, err := create(reg.host + "/team/bot:1")
		require.NoError(t, err)
		assert.Equal(t, reg.host+"/team/bot:1@"+signedDigest, p.Spec.Containers[0].Image)

		for image, reason := range map[string]string{
			reg.host + "/team/stranger:1": "no trusted signer signed",
			reg.host + "/team/bare:1":     "no signature refers to",
			unreachable:                   "could not be checked",
		} {
			_, err := create(image)
			require.Error(t, err, image)
			assert.True(t, apierrors.IsForbidden(err), "%v", err)
			assert.Contains(t, err.Error(), reason)
		}
	})
}

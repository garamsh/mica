package trust_test

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mvmd/lib/trust"
)

// pushReferrer pushes a manifest of artifactType referring to subject, with one layer of layerType
// holding data. Its config's media type is artifactType too, because the in-memory registry lists a
// referrer's artifact type from its config alone.
func pushReferrer(t *testing.T, repo *remote.Repository, subject ocispec.Descriptor, artifactType, layerType string, data []byte) {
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
	_, err = oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, artifactType, oras.PackManifestOptions{
		Subject: &subject, Layers: []ocispec.Descriptor{blob}, ConfigDescriptor: &config,
	})
	require.NoError(t, err)
}

// The cosign and Notation signatures referring to an artifact are read; an SBOM referring to it,
// though its layer has a signature's media type, and a layer of a signature manifest that is no
// signature are not, which shows the reading goes by both types.
func TestReadSignatures_ReadsTheSignatureReferrersAlone(t *testing.T) {
	srv := httptest.NewTLSServer(registry.New(registry.WithReferrersSupport(true), registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	repo, err := remote.NewRepository(strings.TrimPrefix(srv.URL, "https://") + "/plugins/node")
	require.NoError(t, err)
	repo.Client = &auth.Client{Client: srv.Client()}
	ctx := context.Background()
	subject, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, "application/vnd.example", oras.PackManifestOptions{})
	require.NoError(t, err)

	pushReferrer(t, repo, subject, trust.MediaTypeSigstoreBundle, trust.MediaTypeSigstoreBundle, []byte(`{"bundle":1}`))
	pushReferrer(t, repo, subject, "application/vnd.cncf.notary.signature", trust.MediaTypeNotationJWS, []byte(`{"jws":1}`))
	pushReferrer(t, repo, subject, "application/vnd.cncf.notary.signature", "application/octet-stream", []byte("not a signature"))
	pushReferrer(t, repo, subject, "application/spdx+json", trust.MediaTypeSigstoreBundle, []byte(`{"spdx":1}`))

	var referrers []ocispec.Descriptor
	require.NoError(t, repo.Referrers(ctx, subject, "", func(page []ocispec.Descriptor) error {
		referrers = append(referrers, page...)
		return nil
	}))
	require.Len(t, referrers, 4, "the registry lists every referrer")

	sigs, err := trust.ReadSignatures(ctx, repo, referrers)
	require.NoError(t, err)
	assert.ElementsMatch(t, []trust.Signature{
		{MediaType: trust.MediaTypeSigstoreBundle, Content: []byte(`{"bundle":1}`)},
		{MediaType: trust.MediaTypeNotationJWS, Content: []byte(`{"jws":1}`)},
	}, sigs)
}

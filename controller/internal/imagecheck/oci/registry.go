// Package oci reads an image's digest, signatures and SBOM from an OCI registry through the
// registry's API, with the OCI 1.1 referrers API or, where a registry lacks it, the referrers tag
// schema.
package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mvmd/controller/internal/imagecheck"
	"github.com/garamsh/mvmd/lib/trust"
)

// The bounds on what one image's check reads, so a registry cannot make the webhook read without
// end.
const (
	// maxSignatures is how many signature referrers are read; the rest are not.
	maxSignatures = 16
	// maxManifestSize is the largest referrer manifest read.
	maxManifestSize = 64 << 10
	// maxSignatureSize is the largest signature blob read; a larger one is skipped.
	maxSignatureSize = 1 << 20
)

// mediaTypeNotationSignature is the artifact type of a Notation signature's manifest.
const mediaTypeNotationSignature = "application/vnd.cncf.notary.signature"

// signatureArtifactTypes are the referrers' artifact types whose layers are signatures lib/trust
// reads.
var signatureArtifactTypes = []string{trust.MediaTypeSigstoreBundle, mediaTypeNotationSignature}

// signatureMediaTypes are the layer media types read as signatures.
var signatureMediaTypes = []string{trust.MediaTypeSigstoreBundle, trust.MediaTypeNotationJWS, trust.MediaTypeNotationCOSE}

// sbomArtifactTypes are the referrers' artifact types taken for an SBOM: SPDX, CycloneDX and Syft.
var sbomArtifactTypes = []string{
	"application/spdx+json",
	"text/spdx",
	"application/vnd.cyclonedx+json",
	"application/vnd.cyclonedx+xml",
	"application/vnd.syft+json",
}

// Registry reaches registries over HTTPS with an HTTP client.
type Registry struct {
	client *http.Client
}

// New returns a Registry that reaches registries with client, whose transport holds the
// certificate authorities trusted.
func New(client *http.Client) Registry {
	return Registry{client: client}
}

// Inspect resolves ref to its digest, then reads the signatures and the SBOM that refer to it.
func (r Registry) Inspect(ctx context.Context, ref imagecheck.Reference, creds imagecheck.Credentials) (imagecheck.Artifact, error) {
	repo, err := remote.NewRepository(ref.Registry + "/" + ref.Repository)
	if err != nil {
		return imagecheck.Artifact{}, err
	}
	repo.Client = &auth.Client{
		Client: r.client,
		Cache:  auth.NewCache(),
		Credential: func(_ context.Context, hostport string) (auth.Credential, error) {
			c, ok := creds.Lookup(hostport)
			if !ok {
				return auth.EmptyCredential, nil
			}
			return auth.Credential{Username: c.Username, Password: c.Password, RefreshToken: c.IdentityToken, AccessToken: c.RegistryToken}, nil
		},
	}
	target := ref.Digest
	if target == "" {
		target = ref.Tag
	}
	desc, err := repo.Resolve(ctx, target)
	if err != nil {
		return imagecheck.Artifact{}, fmt.Errorf("resolve: %w", err)
	}
	var referrers []ocispec.Descriptor
	err = repo.Referrers(ctx, desc, "", func(page []ocispec.Descriptor) error {
		referrers = append(referrers, page...)
		return nil
	})
	if err != nil {
		return imagecheck.Artifact{}, fmt.Errorf("list the referrers of %s: %w", desc.Digest, err)
	}
	slices.SortFunc(referrers, func(a, b ocispec.Descriptor) int { return strings.Compare(a.Digest.String(), b.Digest.String()) })

	out := imagecheck.Artifact{Digest: desc.Digest.String()}
	read := 0
	for _, d := range referrers {
		switch {
		case slices.Contains(signatureArtifactTypes, d.ArtifactType) && read < maxSignatures:
			read++
			sigs, err := signatures(ctx, repo, d)
			if err != nil {
				return imagecheck.Artifact{}, fmt.Errorf("read the signature %s: %w", d.Digest, err)
			}
			out.Signatures = append(out.Signatures, sigs...)
		case slices.Contains(sbomArtifactTypes, d.ArtifactType) && out.SBOM == "":
			out.SBOM = ref.Registry + "/" + ref.Repository + "@" + d.Digest.String()
		}
	}
	return out, nil
}

// signatures reads the signature blobs of the referrer manifest d.
func signatures(ctx context.Context, repo *remote.Repository, d ocispec.Descriptor) ([]trust.Signature, error) {
	if d.Size > maxManifestSize {
		return nil, fmt.Errorf("the manifest is %d bytes, over %d", d.Size, maxManifestSize)
	}
	raw, err := content.FetchAll(ctx, repo, d)
	if err != nil {
		return nil, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the manifest is not an OCI image manifest")
	}
	var out []trust.Signature
	for _, layer := range m.Layers {
		if !slices.Contains(signatureMediaTypes, layer.MediaType) || layer.Size > maxSignatureSize {
			continue
		}
		blob, err := content.FetchAll(ctx, repo.Blobs(), layer)
		if err != nil {
			return nil, err
		}
		out = append(out, trust.Signature{MediaType: layer.MediaType, Content: blob})
	}
	return out, nil
}

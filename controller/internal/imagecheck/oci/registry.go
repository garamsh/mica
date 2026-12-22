// Package oci reads an image's digest, signatures and SBOM from an OCI registry through the
// registry's API, with the OCI 1.1 referrers API or, where a registry lacks it, the referrers tag
// schema.
package oci

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mica/controller/internal/imagecheck"
	"github.com/garamsh/mica/lib/trust"
)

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
	sigs, err := trust.ReadSignatures(ctx, repo, referrers)
	if err != nil {
		return imagecheck.Artifact{}, err
	}
	out := imagecheck.Artifact{Digest: desc.Digest.String(), Signatures: sigs}
	slices.SortFunc(referrers, func(a, b ocispec.Descriptor) int { return strings.Compare(a.Digest.String(), b.Digest.String()) })
	for _, d := range referrers {
		if slices.Contains(sbomArtifactTypes, d.ArtifactType) {
			out.SBOM = ref.Registry + "/" + ref.Repository + "@" + d.Digest.String()
			break
		}
	}
	return out, nil
}

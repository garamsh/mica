// Package oci reads a plugin's manifest, blobs and signatures from an OCI registry through the
// registry's API, finding the signatures with the OCI 1.1 referrers API or, where a registry lacks
// it, the referrers tag schema. It pulls anonymously.
package oci

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/trust"
)

var _ node.PluginRegistry = Registry{}

// Registry reaches registries over HTTPS with an HTTP client.
type Registry struct {
	client *http.Client
}

// New returns a Registry that reaches registries with client.
func New(client *http.Client) Registry {
	return Registry{client: client}
}

func (r Registry) repository(name string) (*remote.Repository, error) {
	repo, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	repo.Client = &auth.Client{Client: r.client, Cache: auth.NewCache(), Credential: auth.StaticCredential("", auth.EmptyCredential)}
	return repo, nil
}

// Manifest reads the manifest d names, at most node.MaxPluginManifest bytes.
func (r Registry) Manifest(ctx context.Context, repository string, d trust.Digest) ([]byte, error) {
	repo, err := r.repository(repository)
	if err != nil {
		return nil, err
	}
	desc, rc, err := repo.Manifests().FetchReference(ctx, d.String())
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if desc.Size > node.MaxPluginManifest {
		return nil, fmt.Errorf("the manifest is %d bytes, over %d", desc.Size, node.MaxPluginManifest)
	}
	b, err := io.ReadAll(io.LimitReader(rc, node.MaxPluginManifest+1))
	if err != nil {
		return nil, err
	}
	if len(b) > node.MaxPluginManifest {
		return nil, fmt.Errorf("the manifest is over %d bytes", node.MaxPluginManifest)
	}
	return b, nil
}

// Blob reads the blob b names.
func (r Registry) Blob(ctx context.Context, repository string, b node.PluginBlob) (io.ReadCloser, error) {
	repo, err := r.repository(repository)
	if err != nil {
		return nil, err
	}
	return repo.Blobs().Fetch(ctx, ocispec.Descriptor{MediaType: b.MediaType, Digest: digest.Digest(b.Digest.String()), Size: b.Size})
}

// Signatures reads the signature blobs of the referrers of d through lib/trust.
func (r Registry) Signatures(ctx context.Context, repository string, d trust.Digest) ([]trust.Signature, error) {
	repo, err := r.repository(repository)
	if err != nil {
		return nil, err
	}
	desc, err := repo.Resolve(ctx, d.String())
	if err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	var referrers []ocispec.Descriptor
	err = repo.Referrers(ctx, desc, "", func(page []ocispec.Descriptor) error {
		referrers = append(referrers, page...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list the referrers: %w", err)
	}
	return trust.ReadSignatures(ctx, repo, referrers)
}

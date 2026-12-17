package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"

	libplugin "github.com/garamsh/mvmd/lib/plugin"
)

// Repository is the remote repository of ref, authenticated with the credentials of the Docker
// configuration (docker login, oras login), anonymous where it has none.
func Repository(ref string) (*remote.Repository, error) {
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, err
	}
	store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("the Docker credentials: %w", err)
	}
	repo.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache(), Credential: credentials.Credential(store)}
	return repo, nil
}

// FetchFeature reads the Feature an OCI reference names: its manifest's devcontainers layer.
func FetchFeature(ctx context.Context, ref string) (Feature, error) {
	repo, err := Repository(ref)
	if err != nil {
		return Feature{}, err
	}
	desc, raw, err := oras.FetchBytes(ctx, repo, ref, oras.DefaultFetchBytesOptions)
	if err != nil {
		return Feature{}, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Feature{}, fmt.Errorf("%s: %w", ref, err)
	}
	for _, l := range m.Layers {
		if l.MediaType != MediaTypeFeatureLayer {
			continue
		}
		if l.Size > maxFeatureBytes {
			return Feature{}, fmt.Errorf("%s: its layer is %d bytes", ref, l.Size)
		}
		b, err := content.FetchAll(ctx, repo, l)
		if err != nil {
			return Feature{}, err
		}
		return ReadTar(ref, desc.Digest.String(), bytes.NewReader(b))
	}
	return Feature{}, fmt.Errorf("%s holds no layer of %s", ref, MediaTypeFeatureLayer)
}

// Pushed is one plugin push copied.
type Pushed struct {
	Tag, Digest string
	// Signature is the digest of the signature's manifest, empty when unsigned.
	Signature string
}

// Push copies every tagged plugin of the layout at dir to target, a repository, and, with a key,
// pushes a cosign signature of each manifest as a referrer of it (ADR 0152 item 5).
func Push(ctx context.Context, dir string, target oras.Target, key sign.Keypair) ([]Pushed, error) {
	store, err := oci.New(dir)
	if err != nil {
		return nil, err
	}
	var tags []string
	if err := store.Tags(ctx, "", func(t []string) error { tags = append(tags, t...); return nil }); err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return nil, fmt.Errorf("%s holds no tagged plugin", dir)
	}
	slices.Sort(tags)
	var out []Pushed
	for _, tag := range tags {
		desc, err := oras.Copy(ctx, store, tag, target, tag, oras.DefaultCopyOptions)
		if err != nil {
			return out, fmt.Errorf("%s: %w", tag, err)
		}
		if desc.ArtifactType != "" && desc.ArtifactType != libplugin.ArtifactType {
			return out, fmt.Errorf("%s is a %s, not a plugin", tag, desc.ArtifactType)
		}
		p := Pushed{Tag: tag, Digest: desc.Digest.String()}
		if key != nil {
			if p.Signature, err = pushSignature(ctx, store, target, desc, key); err != nil {
				return out, fmt.Errorf("%s: the signature: %w", tag, err)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// pushSignature signs the manifest desc and pushes the bundle as a referrer manifest, as cosign
// stores a Sigstore bundle.
func pushSignature(ctx context.Context, store content.Fetcher, target oras.Target, desc ocispec.Descriptor, key sign.Keypair) (string, error) {
	raw, err := content.FetchAll(ctx, store, desc)
	if err != nil {
		return "", err
	}
	sig, err := SignManifest(raw, key)
	if err != nil {
		return "", err
	}
	blob := content.NewDescriptorFromBytes(sig.MediaType, sig.Content)
	if err := target.Push(ctx, blob, io.NopCloser(bytes.NewReader(sig.Content))); err != nil {
		return "", err
	}
	subject := ocispec.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest, Size: desc.Size}
	m, err := oras.PackManifest(ctx, target, oras.PackManifestVersion1_1, sig.MediaType, oras.PackManifestOptions{
		Subject: &subject,
		Layers:  []ocispec.Descriptor{blob},
		ManifestAnnotations: map[string]string{
			ocispec.AnnotationCreated: "1970-01-01T00:00:00Z",
		},
	})
	if err != nil {
		return "", err
	}
	return m.Digest.String(), nil
}

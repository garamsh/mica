package trust

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
)

// The bounds on what ReadSignatures reads, so a registry cannot make its caller read without end.
const (
	// maxSignatures is how many signature referrers are read; the rest are not.
	maxSignatures = 16
	// maxReferrerManifest is the largest referrer manifest read.
	maxReferrerManifest = 64 << 10
	// maxSignatureSize is the largest signature blob read; a larger one is skipped.
	maxSignatureSize = 1 << 20
)

// mediaTypeNotationSignature is the artifact type of a Notation signature's manifest.
const mediaTypeNotationSignature = "application/vnd.cncf.notary.signature"

// signatureArtifactTypes are the referrers' artifact types whose layers are signatures this package
// reads.
var signatureArtifactTypes = []string{MediaTypeSigstoreBundle, mediaTypeNotationSignature}

// signatureMediaTypes are the layer media types read as signatures.
var signatureMediaTypes = []string{MediaTypeSigstoreBundle, MediaTypeNotationJWS, MediaTypeNotationCOSE}

// ReadSignatures reads from repo the signature blobs of the referrers, as the registry listed them
// for an artifact, whose artifact type is a cosign or Notation signature's: the first 16 by digest,
// each manifest at most 64 KiB, skipping a blob over 1 MiB or of another media type. It is the one
// call of this package that reaches a registry, so Verify takes what it read.
func ReadSignatures(ctx context.Context, repo *remote.Repository, referrers []ocispec.Descriptor) ([]Signature, error) {
	sorted := slices.Clone(referrers)
	slices.SortFunc(sorted, func(a, b ocispec.Descriptor) int { return strings.Compare(a.Digest.String(), b.Digest.String()) })
	var out []Signature
	read := 0
	for _, d := range sorted {
		if !slices.Contains(signatureArtifactTypes, d.ArtifactType) || read >= maxSignatures {
			continue
		}
		read++
		sigs, err := signatures(ctx, repo, d)
		if err != nil {
			return nil, fmt.Errorf("read the signature %s: %w", d.Digest, err)
		}
		out = append(out, sigs...)
	}
	return out, nil
}

// signatures reads the signature blobs of the referrer manifest d.
func signatures(ctx context.Context, repo *remote.Repository, d ocispec.Descriptor) ([]Signature, error) {
	if d.Size > maxReferrerManifest {
		return nil, fmt.Errorf("the manifest is %d bytes, over %d", d.Size, maxReferrerManifest)
	}
	raw, err := content.FetchAll(ctx, repo, d)
	if err != nil {
		return nil, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the manifest is not an OCI image manifest")
	}
	var out []Signature
	for _, layer := range m.Layers {
		if !slices.Contains(signatureMediaTypes, layer.MediaType) || layer.Size > maxSignatureSize {
			continue
		}
		blob, err := content.FetchAll(ctx, repo.Blobs(), layer)
		if err != nil {
			return nil, err
		}
		out = append(out, Signature{MediaType: layer.MediaType, Content: blob})
	}
	return out, nil
}

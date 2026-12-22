package plugin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"google.golang.org/protobuf/encoding/protojson"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"

	libplugin "github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/trust"
)

// Layer is one built EROFS file and its media type.
type Layer struct {
	MediaType string
	Path      string
}

// pushFile adds the file p to the store as a blob of mediaType, unless the store has it.
func pushFile(ctx context.Context, store *oci.Store, mediaType, p string) (ocispec.Descriptor, error) {
	f, err := os.Open(p)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() { _ = f.Close() }()
	d, err := digest.SHA256.FromReader(f)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: info.Size()}
	if has, err := store.Exists(ctx, desc); err != nil || has {
		return desc, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ocispec.Descriptor{}, err
	}
	return desc, store.Push(ctx, desc, f)
}

// AddToLayout adds the plugin of cfg and its layers to the OCI image layout at dir, tagged
// libplugin.Tag(cfg.Version, cfg.Base), and returns the manifest's descriptor.
func AddToLayout(ctx context.Context, dir string, cfg libplugin.Config, layers []Layer) (ocispec.Descriptor, error) {
	store, err := oci.New(dir)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	cfgDesc := content.NewDescriptorFromBytes(libplugin.MediaTypeConfig, raw)
	if has, err := store.Exists(ctx, cfgDesc); err != nil {
		return ocispec.Descriptor{}, err
	} else if !has {
		if _, err := oras.PushBytes(ctx, store, libplugin.MediaTypeConfig, raw); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	var descs []ocispec.Descriptor
	for _, l := range layers {
		d, err := pushFile(ctx, store, l.MediaType, l.Path)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		descs = append(descs, d)
	}
	tag := libplugin.Tag(cfg.Version, cfg.Base)
	desc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, libplugin.ArtifactType, oras.PackManifestOptions{
		Layers:           descs,
		ConfigDescriptor: &cfgDesc,
		ManifestAnnotations: map[string]string{
			ocispec.AnnotationTitle:   cfg.Name,
			ocispec.AnnotationVersion: cfg.Version,
			ocispec.AnnotationCreated: "1970-01-01T00:00:00Z",
			ocispec.AnnotationRefName: tag,
		},
	})
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	return desc, store.Tag(ctx, desc, tag)
}

// Key is a cosign signing key: an ECDSA P-256 private key.
type Key struct{ priv *ecdsa.PrivateKey }

// LoadKey reads an unencrypted PEM private key, which must be ECDSA P-256, the key cosign makes.
func LoadKey(p []byte) (*Key, error) {
	priv, err := cryptoutils.UnmarshalPEMToPrivateKey(p, cryptoutils.SkipPassword)
	if err != nil {
		return nil, fmt.Errorf("the signing key: %w", err)
	}
	k, ok := priv.(*ecdsa.PrivateKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, errors.New("the signing key is not an ECDSA P-256 key")
	}
	return &Key{priv: k}, nil
}

// SignManifest is a cosign signature of the manifest raw: a Sigstore bundle whose message digest is
// the manifest's digest, signed with k, the form lib/trust checks against a trusted key (ADR 0149
// item 3). It is built from the bundle's own types, as sigstore-go's signer builds one for a key.
func SignManifest(raw []byte, k *Key) (trust.Signature, error) {
	sum := sha256.Sum256(raw)
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, sum[:])
	if err != nil {
		return trust.Signature{}, err
	}
	der, err := cryptoutils.MarshalPublicKeyToDER(k.priv.Public())
	if err != nil {
		return trust.Signature{}, err
	}
	hint := sha256.Sum256(der)
	b := &protobundle.Bundle{
		MediaType: trust.MediaTypeSigstoreBundle,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_PublicKey{PublicKey: &protocommon.PublicKeyIdentifier{
				Hint: base64.StdEncoding.EncodeToString(hint[:]),
			}},
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: sum[:]},
			Signature:     sig,
		}},
	}
	j, err := protojson.Marshal(b)
	if err != nil {
		return trust.Signature{}, err
	}
	return trust.Signature{MediaType: trust.MediaTypeSigstoreBundle, Content: j}, nil
}

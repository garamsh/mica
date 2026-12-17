package plugin

import (
	"context"
	"crypto"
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
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	"google.golang.org/protobuf/encoding/protojson"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"

	libplugin "github.com/garamsh/mvmd/lib/plugin"
	"github.com/garamsh/mvmd/lib/trust"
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

// keypair signs with a key the caller holds; sigstore-go's own keypair makes a key of its own.
type keypair struct {
	signer  crypto.Signer
	details signature.AlgorithmDetails
}

// LoadKey reads an unencrypted PEM private key, ECDSA P-256 or Ed25519, as a cosign keypair.
func LoadKey(p []byte) (sign.Keypair, error) {
	priv, err := cryptoutils.UnmarshalPEMToPrivateKey(p, cryptoutils.SkipPassword)
	if err != nil {
		return nil, fmt.Errorf("the signing key: %w", err)
	}
	s, ok := priv.(crypto.Signer)
	if !ok {
		return nil, errors.New("the signing key cannot sign")
	}
	details, err := signature.GetDefaultAlgorithmDetails(s.Public())
	if err != nil {
		return nil, fmt.Errorf("the signing key: %w", err)
	}
	return keypair{signer: s, details: details}, nil
}

func (k keypair) GetHashAlgorithm() protocommon.HashAlgorithm { return k.details.GetProtoHashType() }
func (k keypair) GetSigningAlgorithm() protocommon.PublicKeyDetails {
	return k.details.GetSignatureAlgorithm()
}
func (k keypair) GetHint() []byte {
	der, err := cryptoutils.MarshalPublicKeyToDER(k.signer.Public())
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(der)
	return []byte(base64.StdEncoding.EncodeToString(sum[:]))
}
func (k keypair) GetKeyAlgorithm() string        { return "" }
func (k keypair) GetPublicKey() crypto.PublicKey { return k.signer.Public() }
func (k keypair) GetPublicKeyPem() (string, error) {
	b, err := cryptoutils.MarshalPublicKeyToPEM(k.signer.Public())
	return string(b), err
}
func (k keypair) SignData(_ context.Context, data []byte) ([]byte, []byte, error) {
	h := k.details.GetHashType()
	toSign := data
	if h != crypto.Hash(0) {
		hh := h.New()
		hh.Write(data)
		toSign = hh.Sum(nil)
	}
	sig, err := k.signer.Sign(rand.Reader, toSign, h)
	return sig, toSign, err
}

// SignManifest is a cosign signature of the manifest raw: a Sigstore bundle whose message digest is
// the manifest's digest, the form lib/trust checks against a trusted key (ADR 0149 item 3).
func SignManifest(raw []byte, k sign.Keypair) (trust.Signature, error) {
	b, err := sign.Bundle(&sign.PlainData{Data: raw}, k, sign.BundleOptions{})
	if err != nil {
		return trust.Signature{}, err
	}
	j, err := protojson.Marshal(b)
	if err != nil {
		return trust.Signature{}, err
	}
	return trust.Signature{MediaType: trust.MediaTypeSigstoreBundle, Content: j}, nil
}

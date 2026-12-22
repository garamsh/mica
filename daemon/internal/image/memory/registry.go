// Package memory holds the in-memory substitutes for the ports of package
// image. They serve tests and development; each can be told to fail at a named
// step, so the state-after-failure column of ADR 0007 can be tested.
package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	machinememory "github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

// Layer is a layer a Registry serves: its media type and bytes.
type Layer struct {
	MediaType string
	Content   []byte
}

// Image is an image a Registry holds for one platform.
type Image struct {
	Platform image.Platform
	Config   image.Config
	Layers   []Layer
	// Docker serves the image as a Docker image manifest v2 schema 2: its
	// manifest and config carry the Docker media types, and a layer's Docker
	// media type is kept as given. Manifest reads them as the OCI ones, as the
	// node's registry client does (ADR 0078).
	Docker bool
}

// The manifest media types the Registry serves.
const (
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	// Schema1Manifest is the media type of a Docker image manifest schema 1,
	// which a pull refuses.
	Schema1Manifest = "application/vnd.docker.distribution.manifest.v1+prettyjws"
)

// dockerTypes maps each Docker image manifest v2 schema 2 media type of a
// config or a layer to the OCI media type it is read as, one for one, as the
// node's registry client does (ADR 0078).
var dockerTypes = map[string]string{
	"application/vnd.docker.container.image.v1+json":            "application/vnd.oci.image.config.v1+json",
	"application/vnd.docker.image.rootfs.diff.tar":              "application/vnd.oci.image.layer.v1.tar",
	"application/vnd.docker.image.rootfs.diff.tar.gzip":         "application/vnd.oci.image.layer.v1.tar+gzip",
	"application/vnd.docker.image.rootfs.foreign.diff.tar":      "application/vnd.oci.image.layer.nondistributable.v1.tar",
	"application/vnd.docker.image.rootfs.foreign.diff.tar.gzip": "application/vnd.oci.image.layer.nondistributable.v1.tar+gzip",
}

// ociType is the OCI media type a descriptor's media type is read as.
func ociType(mediaType string) string {
	if oci, ok := dockerTypes[mediaType]; ok {
		return oci
	}
	return mediaType
}

// Registry is an in-memory image.Registry. Its steps are "manifest", "config"
// and "layer". It checks every layer against its descriptor's size and digest
// as the contract says, so a layer changed after it was added fails when read.
type Registry struct {
	machinememory.Failures

	mu     sync.Mutex
	images map[string]stored
	blobs  map[string][]byte
	// required maps a registry host to the credential a request for a
	// repository of it must carry in its context.
	required map[string]image.RegistryCredential
}

type stored struct {
	platform image.Platform
	// mediaType is the media type of the manifest as served, and manifest its
	// descriptors with the media types they are served with.
	mediaType string
	manifest  image.Manifest
	config    image.Config
}

// NewRegistry returns a Registry that holds no image.
func NewRegistry() *Registry {
	return &Registry{images: make(map[string]stored), blobs: make(map[string][]byte)}
}

// Add makes the repository hold the image and returns the reference that
// names it. The same image added again gets the same reference.
func (r *Registry) Add(repository string, img Image) image.Reference {
	r.mu.Lock()
	defer r.mu.Unlock()
	config := img.Config
	encoded := fmt.Appendf(nil, "%#v", config)
	mediaType, configType := ociManifest, "application/vnd.oci.image.config.v1+json"
	if img.Docker {
		mediaType, configType = dockerManifest, "application/vnd.docker.container.image.v1+json"
	}
	manifest := image.Manifest{Config: image.Descriptor{MediaType: configType, Digest: digestOf(encoded), Size: int64(len(encoded))}}
	id := sha256.New()
	fmt.Fprintf(id, "%s|%v|%s|", mediaType, img.Platform, manifest.Config.Digest)
	for _, l := range img.Layers {
		d := image.Descriptor{MediaType: l.MediaType, Digest: digestOf(l.Content), Size: int64(len(l.Content))}
		manifest.Layers = append(manifest.Layers, d)
		r.blobs[d.Digest] = slices.Clone(l.Content)
		fmt.Fprintf(id, "%s,", d.Digest)
	}
	digest := "sha256:" + hex.EncodeToString(id.Sum(nil))
	r.images[repository+"@"+digest] = stored{platform: img.Platform, mediaType: mediaType, manifest: manifest, config: config}
	return image.Reference{Repository: repository, Digest: machine.ImageDigest(digest)}
}

// AddSchema1 makes the repository hold a Docker image manifest schema 1 for
// the platform and returns the reference that names it. Manifest refuses it,
// as the node's registry client refuses any manifest that is not an OCI or a
// Docker v2 one (ADR 0078).
func (r *Registry) AddSchema1(repository string, platform image.Platform) image.Reference {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := sha256.New()
	fmt.Fprintf(id, "%s|%v|%s", Schema1Manifest, platform, repository)
	digest := "sha256:" + hex.EncodeToString(id.Sum(nil))
	r.images[repository+"@"+digest] = stored{platform: platform, mediaType: Schema1Manifest}
	return image.Reference{Repository: repository, Digest: machine.ImageDigest(digest)}
}

// Tamper replaces the bytes served for the layer's digest, as a registry
// serving other content than it advertised does.
func (r *Registry) Tamper(layer image.Descriptor, content []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[layer.Digest] = slices.Clone(content)
}

// Manifest implements image.Registry.
func (r *Registry) Manifest(ctx context.Context, ref image.Reference, platform image.Platform) (image.Manifest, error) {
	if err := r.Enter("manifest"); err != nil {
		return image.Manifest{}, err
	}
	if err := r.authorized(ctx, ref); err != nil {
		return image.Manifest{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.images[ref.Repository+"@"+string(ref.Digest)]
	if !ok {
		return image.Manifest{}, fmt.Errorf("%s@%s is not in the registry", ref.Repository, ref.Digest)
	}
	if s.mediaType != ociManifest && s.mediaType != dockerManifest {
		return image.Manifest{}, fmt.Errorf("manifest %s has media type %q, which is not an OCI or Docker v2 image manifest or index", ref.Digest, s.mediaType)
	}
	if s.platform != platform {
		return image.Manifest{}, fmt.Errorf("no manifest for platform %v", platform)
	}
	return s.read(), nil
}

// read is the stored manifest, a Docker one with each descriptor's media type
// as the OCI one it is read as. An OCI manifest's descriptors are read as
// served.
func (s stored) read() image.Manifest {
	m := s.manifest
	m.Layers = slices.Clone(m.Layers)
	if s.mediaType != dockerManifest {
		return m
	}
	m.Config.MediaType = ociType(m.Config.MediaType)
	for i := range m.Layers {
		m.Layers[i].MediaType = ociType(m.Layers[i].MediaType)
	}
	return m
}

// Check implements image.Registry: it fails when the context's credentials
// do not satisfy the registry, or the image is not in it.
func (r *Registry) Check(ctx context.Context, ref image.Reference) error {
	if err := r.Enter("check"); err != nil {
		return err
	}
	if err := r.authorized(ctx, ref); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.images[ref.Repository+"@"+string(ref.Digest)]; !ok {
		return fmt.Errorf("%s@%s is not in the registry", ref.Repository, ref.Digest)
	}
	return nil
}

// Config implements image.Registry.
func (r *Registry) Config(ctx context.Context, ref image.Reference, config image.Descriptor) (image.Config, error) {
	if err := r.Enter("config"); err != nil {
		return image.Config{}, err
	}
	if err := r.authorized(ctx, ref); err != nil {
		return image.Config{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.images[ref.Repository+"@"+string(ref.Digest)]
	if !ok || s.read().Config != config {
		return image.Config{}, fmt.Errorf("config %s is not in the registry", config.Digest)
	}
	c := s.config
	c.Entrypoint, c.Cmd, c.Env = slices.Clone(c.Entrypoint), slices.Clone(c.Cmd), slices.Clone(c.Env)
	return c, nil
}

// Layer implements image.Registry.
func (r *Registry) Layer(ctx context.Context, ref image.Reference, layer image.Descriptor) (io.ReadCloser, error) {
	if err := r.Enter("layer"); err != nil {
		return nil, err
	}
	if err := r.authorized(ctx, ref); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	content, ok := r.blobs[layer.Digest]
	if !ok {
		return nil, fmt.Errorf("layer %s is not in the registry", layer.Digest)
	}
	return io.NopCloser(&verifying{src: bytes.NewReader(slices.Clone(content)), want: layer, sum: sha256.New()}), nil
}

// verifying reads the layer and fails at its end, or sooner, when what it read
// is not what the descriptor says.
type verifying struct {
	src  io.Reader
	want image.Descriptor
	sum  interface {
		io.Writer
		Sum([]byte) []byte
	}
	read int64
}

func (v *verifying) Read(p []byte) (int, error) {
	n, err := v.src.Read(p)
	v.sum.Write(p[:n])
	v.read += int64(n)
	if v.read > v.want.Size {
		return n, fmt.Errorf("layer %s is longer than its size %d", v.want.Digest, v.want.Size)
	}
	if errors.Is(err, io.EOF) {
		switch {
		case v.read != v.want.Size:
			return n, fmt.Errorf("layer %s is %d bytes, not %d", v.want.Digest, v.read, v.want.Size)
		case "sha256:"+hex.EncodeToString(v.sum.Sum(nil)) != v.want.Digest:
			return n, fmt.Errorf("layer %s does not hash to its digest", v.want.Digest)
		}
	}
	return n, err
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RequireCredential makes the registry refuse every request for a repository
// of the host unless the request's context carries exactly this credential
// for the host (image.WithRegistryCredentials), as a registry that asks for
// authentication does.
func (r *Registry) RequireCredential(host string, c image.RegistryCredential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.required == nil {
		r.required = map[string]image.RegistryCredential{}
	}
	r.required[host] = c
}

// authorized refuses a request that lacks the credential its repository's
// host requires. The refusal names the host and never a credential.
func (r *Registry) authorized(ctx context.Context, ref image.Reference) error {
	host, _, _ := strings.Cut(ref.Repository, "/")
	r.mu.Lock()
	want, ok := r.required[host]
	r.mu.Unlock()
	if !ok {
		return nil
	}
	if got, brought := image.RegistryCredentialsFrom(ctx)[host]; !brought || got != want {
		return fmt.Errorf("%s: unauthorized: basic credential not found", host)
	}
	return nil
}

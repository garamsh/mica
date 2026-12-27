// Package ociregistry is the Registry port of package image over an OCI
// distribution registry, on oras-go's client. It fetches by digest only and
// checks every byte it hands on against the descriptor that named it (ADR
// 0005, ADR 0007).
package ociregistry

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mica/daemon/internal/image"
)

// maxJSONBytes bounds a manifest, an index and a config, the only blobs the
// host parses.
const maxJSONBytes = 4 << 20

// dockerTypes maps each Docker image manifest v2 schema 2 media type to the
// OCI media type it is read as, one for one, as containerd v2.4.3's
// ConvertDockerMediaTypeToOCI does (ADR 0078). Schema 1 has no entry.
var dockerTypes = map[string]string{
	"application/vnd.docker.distribution.manifest.v2+json":      ocispec.MediaTypeImageManifest,
	"application/vnd.docker.distribution.manifest.list.v2+json": ocispec.MediaTypeImageIndex,
	"application/vnd.docker.container.image.v1+json":            ocispec.MediaTypeImageConfig,
	"application/vnd.docker.image.rootfs.diff.tar":              ocispec.MediaTypeImageLayer,
	"application/vnd.docker.image.rootfs.diff.tar.gzip":         ocispec.MediaTypeImageLayerGzip,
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

// Credential is what a registry is asked to accept as the node's identity. It
// prints as redacted, so a log line that holds one leaks nothing.
type Credential struct {
	Username string
	Password string
	// IdentityToken is a registry's identity token, presented in place of a
	// username and password.
	IdentityToken string
}

// String implements fmt.Stringer.
func (Credential) String() string { return "[redacted]" }

// LogValue implements slog.LogValuer.
func (Credential) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Options is what a Registry is built from.
type Options struct {
	// Credentials returns the credential for a registry, named as host:port,
	// and a Credential of no username for none; nil pulls everything
	// anonymously. It and the credentials a call brings in its context
	// (image.WithRegistryCredentials) are the only ways a credential reaches
	// the adapter, which reads no file and no environment variable.
	Credentials func(ctx context.Context, registry string) (Credential, error)
	// RootCAs returns the roots a registry's certificate is verified against,
	// and is called at each request, so a change takes effect without a new
	// Registry. When set, it replaces HTTPClient, which is not used; nil
	// verifies against the system roots.
	RootCAs func(ctx context.Context) (*x509.CertPool, error)
	// HTTPClient carries every request; nil is a client with the default
	// transport. Registries are reached over HTTPS only.
	HTTPClient *http.Client
	// Mirrors maps a registry, named as a reference names it, to the servers
	// asked for its manifests and blobs before it, in order.
	Mirrors map[string][]Mirror
	// LayerDirectory holds blobs as an OCI image layout does, blobs/sha256/<hex>,
	// and is asked for a layer before any server; empty for none.
	LayerDirectory string
	// LayerDirectoryRegistries are the registries, named as a repository
	// names them, whose images' layers are read from LayerDirectory; with none
	// it is not read. Whether a repository holds a blob is that registry's
	// word, so a registry belongs here only when its word is taken for it.
	LayerDirectoryRegistries []string
}

// Registry is an image.Registry over OCI distribution registries.
type Registry struct {
	httpClient      *http.Client
	layerDirectory  string
	layerRegistries []string
	node            func(ctx context.Context, registry string) (Credential, error)
	// client serves every call that brings no credential for its registry,
	// with the node's own credentials and one token cache. A call that does
	// is served by a client of its own (clientFor).
	client  *auth.Client
	mirrors map[string][]mirrorClient
	// mirrorIdle is how long a mirror may send nothing before its request
	// ends, and resumePause the wait before a broken stream's source is asked
	// again, doubled at each try that added nothing.
	mirrorIdle, resumePause time.Duration
}

// New returns a Registry.
func New(opts Options) *Registry {
	httpClient := opts.HTTPClient
	if opts.RootCAs != nil {
		httpClient = &http.Client{Transport: &rootsTransport{roots: opts.RootCAs}}
	}
	r := &Registry{httpClient: httpClient, node: opts.Credentials, layerDirectory: opts.LayerDirectory, layerRegistries: opts.LayerDirectoryRegistries, mirrorIdle: defaultMirrorIdle, resumePause: defaultResumePause}
	r.client = r.newClient(false)
	r.mirrors = make(map[string][]mirrorClient, len(opts.Mirrors))
	for registry, mirrors := range opts.Mirrors {
		for _, m := range mirrors {
			r.mirrors[registry] = append(r.mirrors[registry], r.newMirrorClient(registry, m))
		}
	}
	return r
}

// newClient makes an authentication client with a token cache of its own. One
// that brought is for a pull that brings a credential for its registry: it
// presents that credential in place of the node's own for that registry. The
// shared client never does, and a token it caches was made from the node's
// credentials or none.
func (r *Registry) newClient(brought bool) *auth.Client {
	client := &auth.Client{
		Client: r.httpClient,
		Header: http.Header{"User-Agent": {"micad"}},
		Cache:  auth.NewCache(),
	}
	client.Credential = func(ctx context.Context, registry string) (auth.Credential, error) {
		if brought {
			if c, ok := image.RegistryCredentialsFrom(ctx).ForHost(registry); ok {
				return auth.Credential{Username: c.Username, Password: c.Password, RefreshToken: c.IdentityToken}, nil
			}
		}
		if r.node == nil {
			return auth.EmptyCredential, nil
		}
		c, err := r.node(ctx, registry)
		if err != nil {
			return auth.EmptyCredential, err
		}
		return auth.Credential{Username: c.Username, Password: c.Password, RefreshToken: c.IdentityToken}, nil
	}
	return client
}

// clientFor is the client a call to the reference's registry uses. A pull that
// brings a credential for the registry gets a client, and a token cache, of
// its own for that pull alone, thrown away with it: a token made from its
// credential is never presented for another pull. Every other call shares the
// one client.
func (r *Registry) clientFor(ctx context.Context, ref image.Reference) *auth.Client {
	if _, ok := image.RegistryCredentialsFrom(ctx).For(ref.Repository); !ok {
		return r.client
	}
	own, _ := image.PullPrivate(ctx, func() any { return r.newClient(true) })
	return own.(*auth.Client)
}

// Manifest implements image.Registry. Before a mirror is asked, the registry
// says whether the pull may read the manifest, as it would without one.
func (r *Registry) Manifest(ctx context.Context, ref image.Reference, platform image.Platform) (image.Manifest, error) {
	sources, err := r.sources(ctx, ref)
	if err != nil {
		return image.Manifest{}, err
	}
	if len(sources) > 1 {
		if err := r.Check(ctx, ref); err != nil {
			return image.Manifest{}, err
		}
	}
	top, err := fromFirst(ctx, sources, func(repo *remote.Repository) (fetched, error) {
		desc, body, err := repo.Manifests().FetchReference(ctx, string(ref.Digest))
		if err != nil {
			return fetched{}, fail(ctx, "fetch the manifest", err)
		}
		content, err := readVerified(ctx, body, desc, "manifest")
		return fetched{desc, content}, err
	})
	if err != nil {
		return image.Manifest{}, err
	}
	switch ociType(top.desc.MediaType) {
	case ocispec.MediaTypeImageManifest:
		return parseManifest(top.content)
	case ocispec.MediaTypeImageIndex:
		chosen, err := selectPlatform(top.content, platform)
		if err != nil {
			return image.Manifest{}, err
		}
		content, err := fromFirst(ctx, held(ctx, sources, chosen, isManifest), func(repo *remote.Repository) ([]byte, error) {
			body, err := repo.Manifests().Fetch(ctx, chosen)
			if err != nil {
				return nil, fail(ctx, "fetch the platform manifest", err)
			}
			return readVerified(ctx, body, chosen, "platform manifest")
		})
		if err != nil {
			return image.Manifest{}, err
		}
		return parseManifest(content)
	default:
		return image.Manifest{}, fmt.Errorf("manifest %s has media type %q, which is not an OCI or Docker v2 image manifest or index", ref.Digest, top.desc.MediaType)
	}
}

// fetched is a manifest or an index with what names it.
type fetched struct {
	desc    ocispec.Descriptor
	content []byte
}

// kind is which of a repository's two stores a digest is asked in.
type kind bool

const (
	isBlob     kind = false
	isManifest kind = true
)

// originHolds answers whether the registry, asked with the pull's credentials,
// says the repository holds what desc names. What an image's manifest or index
// names is not proof of that: a repository can hold one that names another
// repository's content.
func originHolds(ctx context.Context, origin *remote.Repository, desc ocispec.Descriptor, k kind) bool {
	exists := origin.Blobs().Exists
	if k == isManifest {
		exists = origin.Manifests().Exists
	}
	ok, err := exists(ctx, desc)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "the registry did not say whether it holds a digest; asking it alone", "digest", desc.Digest, "error", redacted(err))
	}
	return ok && err == nil
}

// held is sources when the registry, the last of them, holds what desc names,
// and the registry alone otherwise, so that a source in front of it serves
// nothing it would not.
func held(ctx context.Context, sources []source, desc ocispec.Descriptor, k kind) []source {
	origin := sources[len(sources)-1:]
	if len(sources) == 1 || originHolds(ctx, origin[0].repo, desc, k) {
		return sources
	}
	return origin
}

// Config implements image.Registry.
func (r *Registry) Config(ctx context.Context, ref image.Reference, config image.Descriptor) (image.Config, error) {
	sources, err := r.sources(ctx, ref)
	if err != nil {
		return image.Config{}, err
	}
	desc, err := toOCI(config)
	if err != nil {
		return image.Config{}, err
	}
	return fromFirst(ctx, held(ctx, sources, desc, isBlob), func(repo *remote.Repository) (image.Config, error) {
		return configOf(ctx, repo, desc)
	})
}

func configOf(ctx context.Context, repo *remote.Repository, desc ocispec.Descriptor) (image.Config, error) {
	body, err := repo.Blobs().Fetch(ctx, desc)
	if err != nil {
		return image.Config{}, fail(ctx, "fetch the config", err)
	}
	content, err := readVerified(ctx, body, desc, "config")
	if err != nil {
		return image.Config{}, err
	}
	var decoded struct {
		Config struct {
			Entrypoint []string
			Cmd        []string
			Env        []string
			WorkingDir string
			User       string
		}
	}
	if err := json.Unmarshal(content, &decoded); err != nil {
		return image.Config{}, fmt.Errorf("decode the config %s: %v", desc.Digest, err)
	}
	c := decoded.Config
	return image.Config{Entrypoint: c.Entrypoint, Cmd: c.Cmd, Env: c.Env, WorkingDir: c.WorkingDir, User: c.User}, nil
}

// Layer implements image.Registry. A stream that breaks is resumed, so the
// reader fails only when no source serves the rest.
func (r *Registry) Layer(ctx context.Context, ref image.Reference, layer image.Descriptor) (io.ReadCloser, error) {
	sources, err := r.sources(ctx, ref)
	if err != nil {
		return nil, err
	}
	desc, err := toOCI(layer)
	if err != nil {
		return nil, err
	}
	if local := r.localLayer(ctx, ref, sources, desc); local != nil {
		return &blamed{verifying: newVerifying(fromNode{local}, layer), elsewhere: func() bool { return true }}, nil
	}
	body := &resuming{ctx: ctx, desc: desc, sources: held(ctx, sources, desc, isBlob), pause: r.resumePause}
	if err := body.open(); err != nil {
		return nil, fail(ctx, "fetch the layer", err)
	}
	return &blamed{verifying: newVerifying(body, layer), elsewhere: func() bool { return body.mirrored }}, nil
}

// blamed marks a layer that does not verify with image.ErrNotFromRegistry when
// bytes of it came from elsewhere.
type blamed struct {
	*verifying
	elsewhere func() bool
}

func (b *blamed) Read(p []byte) (int, error) {
	n, err := b.verifying.Read(p)
	if b.elsewhere() && (errors.Is(err, errSize) || errors.Is(err, errDigest)) {
		err = fmt.Errorf("%w: %w", err, image.ErrNotFromRegistry)
	}
	return n, err
}

// repository is the client of the reference's repository, refusing a
// reference that names a digest of anything but SHA-256, or a tag.
func (r *Registry) repository(ctx context.Context, ref image.Reference) (*remote.Repository, error) {
	if _, err := toOCI(image.Descriptor{Digest: string(ref.Digest)}); err != nil {
		return nil, fmt.Errorf("image reference %q: %w", ref.Digest, err)
	}
	repo, err := remote.NewRepository(ref.Repository)
	if err != nil {
		return nil, fmt.Errorf("repository %q: %v", ref.Repository, err)
	}
	if repo.Reference.Reference != "" {
		return nil, fmt.Errorf("repository %q names a tag or a digest; a pull names the digest in the reference", ref.Repository)
	}
	repo.Client = r.clientFor(ctx, ref)
	repo.ManifestMediaTypes = []string{
		ocispec.MediaTypeImageManifest, ocispec.MediaTypeImageIndex,
		"application/vnd.docker.distribution.manifest.v2+json", "application/vnd.docker.distribution.manifest.list.v2+json",
	}
	return repo, nil
}

// readVerified reads a manifest, an index or a config of at most maxJSONBytes
// and returns it only if it is the descriptor's.
func readVerified(ctx context.Context, body io.ReadCloser, desc ocispec.Descriptor, what string) ([]byte, error) {
	d, err := describe(desc)
	if err != nil {
		body.Close()
		return nil, err
	}
	content, err := readAll(body, d, maxJSONBytes)
	if err != nil {
		return nil, fail(ctx, "read the "+what, err)
	}
	return content, nil
}

func parseManifest(content []byte) (image.Manifest, error) {
	var m ocispec.Manifest
	if err := json.Unmarshal(content, &m); err != nil {
		return image.Manifest{}, fmt.Errorf("decode the manifest: %v", err)
	}
	config, err := describe(m.Config)
	if err != nil {
		return image.Manifest{}, fmt.Errorf("manifest config: %w", err)
	}
	config.MediaType = ociType(config.MediaType)
	out := image.Manifest{Config: config}
	for i, l := range m.Layers {
		d, err := describe(l)
		if err != nil {
			return image.Manifest{}, fmt.Errorf("manifest layer %d: %w", i, err)
		}
		d.MediaType = ociType(d.MediaType)
		out.Layers = append(out.Layers, d)
	}
	return out, nil
}

// selectPlatform returns the first manifest of the index for the platform,
// with the media type the index gives it, which its fetch asks for.
func selectPlatform(content []byte, platform image.Platform) (ocispec.Descriptor, error) {
	var idx ocispec.Index
	if err := json.Unmarshal(content, &idx); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("decode the index: %v", err)
	}
	for _, m := range idx.Manifests {
		if m.Platform == nil || m.Platform.OS != platform.OS || m.Platform.Architecture != platform.Architecture {
			continue
		}
		if ociType(m.MediaType) != ocispec.MediaTypeImageManifest {
			return ocispec.Descriptor{}, fmt.Errorf("the index's manifest for %s/%s has media type %q, which is not an OCI or Docker v2 image manifest", platform.OS, platform.Architecture, m.MediaType)
		}
		if _, err := describe(m); err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("the index's manifest for %s/%s: %w", platform.OS, platform.Architecture, err)
		}
		return m, nil
	}
	return ocispec.Descriptor{}, fmt.Errorf("the index has no manifest for %s/%s", platform.OS, platform.Architecture)
}

// describe is the boundary for a descriptor read from the registry: its digest
// is SHA-256 and its size is not negative.
func describe(d ocispec.Descriptor) (image.Descriptor, error) {
	if err := d.Digest.Validate(); err != nil || d.Digest.Algorithm() != digest.SHA256 {
		return image.Descriptor{}, fmt.Errorf("digest %q is not a SHA-256 digest", d.Digest)
	}
	if d.Size < 0 {
		return image.Descriptor{}, fmt.Errorf("blob %s declares size %d", d.Digest, d.Size)
	}
	return image.Descriptor{MediaType: d.MediaType, Digest: string(d.Digest), Size: d.Size}, nil
}

// toOCI is describe's inverse, for a descriptor the application hands in.
func toOCI(d image.Descriptor) (ocispec.Descriptor, error) {
	o := ocispec.Descriptor{MediaType: d.MediaType, Digest: digest.Digest(d.Digest), Size: d.Size}
	if _, err := describe(o); err != nil {
		return ocispec.Descriptor{}, err
	}
	return o, nil
}

// fail returns the library's failure without its type, keeping the context's
// error when the context ended the call.
func fail(ctx context.Context, op string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("%s: %w", op, cerr)
	}
	if errors.Is(err, errSize) || errors.Is(err, errDigest) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s: %s", op, redacted(err))
}

// query is the query of a URL in an error's text.
var query = regexp.MustCompile(`(https?://[^\s"?]*)\?[^\s"]*`)

// redacted is the error's text with the query of every URL in it removed: a
// signed address to a registry's storage carries its signature there.
func redacted(err error) string {
	return query.ReplaceAllString(strings.TrimSpace(err.Error()), "$1")
}

// Check implements image.Registry: a HEAD of the manifest the reference's
// digest names, which a registry answers only to a client it allows to read
// the repository.
func (r *Registry) Check(ctx context.Context, ref image.Reference) error {
	repo, err := r.repository(ctx, ref)
	if err != nil {
		return err
	}
	if _, err := repo.Manifests().Resolve(ctx, string(ref.Digest)); err != nil {
		return fail(ctx, "check the manifest", err)
	}
	return nil
}

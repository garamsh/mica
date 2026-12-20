package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/plugin"
	"github.com/garamsh/mvmd/lib/trust"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// The bounds on what a plugin's pull reads before it is written to the cache.
const (
	// MaxPluginManifest is the largest plugin manifest read.
	MaxPluginManifest = 64 << 10
	// maxPluginConfig is the largest config blob read.
	maxPluginConfig = 1 << 20
)

// pluginRetry is how long after a failed pull a plugin is pulled again.
const pluginRetry = time.Minute

// pluginRecheck is how long a pulled plugin's verdict stands before its
// signatures are read and checked again, so a TrustPolicy's change or a
// signer's removal reaches a plugin the node already holds.
const pluginRecheck = 5 * time.Minute

// PluginBlob names one blob of a plugin's manifest.
type PluginBlob struct {
	MediaType string
	Digest    trust.Digest
	Size      int64
}

// PluginRegistry reads a plugin's manifest, blobs and signatures from the
// registry of its repository, such as ghcr.io/garamsh/plugins/node. An error
// it answers names no credential.
type PluginRegistry interface {
	// Manifest reads the manifest digest names, at most MaxPluginManifest
	// bytes; the caller checks the bytes against the digest.
	Manifest(ctx context.Context, repository string, digest trust.Digest) ([]byte, error)
	// Blob reads the blob b names; the caller checks its size and digest.
	Blob(ctx context.Context, repository string, b PluginBlob) (io.ReadCloser, error)
	// Signatures reads the cosign and Notation signature blobs of the
	// referrers of digest.
	Signatures(ctx context.Context, repository string, digest trust.Digest) ([]trust.Signature, error)
}

// TrustPolicyReader reads the cluster's TrustPolicy; found is false when the
// cluster has none, or no TrustPolicy CRD.
type TrustPolicyReader interface {
	TrustPolicy(ctx context.Context) (spec workspaceapi.TrustPolicySpec, found bool, err error)
}

// pluginFailure is why a plugin could not be taken: a reason of
// AnnotationPluginsStatus and a message for people.
type pluginFailure struct {
	reason, message string
}

func failPlugin(reason, format string, args ...any) *pluginFailure {
	return &pluginFailure{reason: reason, message: fmt.Sprintf(format, args...)}
}

// pulledPlugin is a plugin whose manifest, config and layers the cache holds,
// with the verdict over its manifest digest and its config.
type pulledPlugin struct {
	verdict trust.Verdict
	// unchecked is why no signature was checked, a TrustPolicy whose signers
	// cannot be read and that requires none; nil when verdict is the check's.
	unchecked error
	config    plugin.Config
	// blobs are the manifest's, the config's and the layers' digests; usr
	// and etc are the layers', etc nil for none.
	blobs []trust.Digest
	usr   trust.Digest
	etc   *trust.Digest
}

// pluginCache holds the blobs of the plugins the node pulled, one read-only
// file each at sha256/<hex> under its directory, whatever the number of VMs
// using them (ADR 0122 item 2). A blob is written in incoming/ and renamed in
// once its size and digest are checked, so a file under sha256/ is always
// the blob its name says.
type pluginCache struct {
	dir string
}

// openPluginCache answers the cache in dir, making it, and removes what a
// pull ended by the node agent's stop left in incoming/.
func openPluginCache(dir string) (pluginCache, error) {
	c := pluginCache{dir: dir}
	if err := os.MkdirAll(filepath.Join(dir, "sha256"), 0o755); err != nil {
		return pluginCache{}, fmt.Errorf("the plugin cache: %w", err)
	}
	if err := os.RemoveAll(c.incoming()); err != nil {
		return pluginCache{}, fmt.Errorf("the plugin cache: %w", err)
	}
	if err := os.Mkdir(c.incoming(), 0o700); err != nil {
		return pluginCache{}, fmt.Errorf("the plugin cache: %w", err)
	}
	return c, nil
}

func (c pluginCache) incoming() string { return filepath.Join(c.dir, "incoming") }

// path is the file of the blob d.
func (c pluginCache) path(d trust.Digest) string {
	return filepath.Join(c.dir, "sha256", strings.TrimPrefix(d.String(), "sha256:"))
}

func (c pluginCache) has(d trust.Digest) bool {
	fi, err := os.Stat(c.path(d))
	return err == nil && fi.Mode().IsRegular()
}

// read answers the blob d, refusing one over limit bytes.
func (c pluginCache) read(d trust.Digest, limit int64) ([]byte, error) {
	f, err := os.Open(c.path(d))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("the blob %s is over %d bytes", d, limit)
	}
	return b, nil
}

// put writes r as the blob d of size bytes, refusing other bytes.
func (c pluginCache) put(d trust.Digest, size int64, r io.Reader) error {
	f, err := os.CreateTemp(c.incoming(), "blob-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, size+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("the blob %s is %d bytes where its manifest says %d", d, n, size)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != d.String() {
		return fmt.Errorf("the blob read is %s, not %s", got, d)
	}
	if err := os.Chmod(tmp, 0o444); err != nil {
		return err
	}
	return os.Rename(tmp, c.path(d))
}

// pluginManifest is what the node agent reads of an OCI image manifest.
type pluginManifest struct {
	ArtifactType string             `json:"artifactType"`
	Config       manifestBlobJSON   `json:"config"`
	Layers       []manifestBlobJSON `json:"layers"`
}

type manifestBlobJSON struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

func (b manifestBlobJSON) blob() (PluginBlob, error) {
	d, err := trust.ParseDigest(b.Digest)
	if err != nil {
		return PluginBlob{}, err
	}
	if b.Size < 0 {
		return PluginBlob{}, fmt.Errorf("the blob %s has a negative size", b.Digest)
	}
	return PluginBlob{MediaType: b.MediaType, Digest: d, Size: b.Size}, nil
}

// parsePluginManifest reads a plugin's manifest (ADR 0122 item 1): its
// artifact type, its config blob, one usr layer and at most one etc layer,
// and answers the config and the layers.
func parsePluginManifest(raw []byte) (PluginBlob, []PluginBlob, error) {
	var m pluginManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return PluginBlob{}, nil, fmt.Errorf("not an OCI image manifest: %w", err)
	}
	if m.ArtifactType != plugin.ArtifactType {
		return PluginBlob{}, nil, fmt.Errorf("the artifact type is %q, not %s", m.ArtifactType, plugin.ArtifactType)
	}
	if m.Config.MediaType != plugin.MediaTypeConfig {
		return PluginBlob{}, nil, fmt.Errorf("the config is %q, not %s", m.Config.MediaType, plugin.MediaTypeConfig)
	}
	config, err := m.Config.blob()
	if err != nil {
		return PluginBlob{}, nil, fmt.Errorf("the config: %w", err)
	}
	if config.Size > maxPluginConfig {
		return PluginBlob{}, nil, fmt.Errorf("the config is %d bytes, over %d", config.Size, maxPluginConfig)
	}
	var usr, etc int
	layers := make([]PluginBlob, 0, len(m.Layers))
	for i, l := range m.Layers {
		switch l.MediaType {
		case plugin.MediaTypeUsrLayer:
			usr++
		case plugin.MediaTypeEtcLayer:
			etc++
		default:
			return PluginBlob{}, nil, fmt.Errorf("layer %d is %q, neither the usr nor the etc layer", i, l.MediaType)
		}
		b, err := l.blob()
		if err != nil {
			return PluginBlob{}, nil, fmt.Errorf("layer %d: %w", i, err)
		}
		layers = append(layers, b)
	}
	if usr != 1 || etc > 1 {
		return PluginBlob{}, nil, fmt.Errorf("%d usr and %d etc layers, where a plugin has one usr layer and at most one etc layer", usr, etc)
	}
	return config, layers, nil
}

// pullPlugin has the cache hold p's manifest, config and layers once its
// manifest is p's digest, a plugin's, and the TrustPolicy allows it; a
// blob already held is not read again. The signatures are read and checked
// at every call, unless the TrustPolicy's signers cannot be read and it
// requires no signature: then none is read, and the plugin is taken unchecked.
func pullPlugin(ctx context.Context, reg PluginRegistry, policies TrustPolicyReader, cache pluginCache, p wantedPlugin, now time.Time) (pulledPlugin, *pluginFailure) {
	var raw []byte
	var err error
	if cache.has(p.Digest) {
		raw, err = cache.read(p.Digest, MaxPluginManifest)
	} else {
		raw, err = reg.Manifest(ctx, p.Repository, p.Digest)
	}
	if err != nil {
		return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "read the manifest %s: %v", p.Digest, err)
	}
	if sum := sha256.Sum256(raw); "sha256:"+hex.EncodeToString(sum[:]) != p.Digest.String() {
		return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "the manifest read is not %s", p.Digest)
	}
	configBlob, layers, err := parsePluginManifest(raw)
	if err != nil {
		return pulledPlugin{}, failPlugin(ReasonPluginNotAPlugin, "%v", err)
	}

	spec, _, err := policies.TrustPolicy(ctx)
	if err != nil {
		return pulledPlugin{}, failPlugin(ReasonTrustPolicyUnreadable, "read the TrustPolicy: %v", err)
	}
	// A policy whose signers cannot be read still says whether a signature
	// is required, so it verifies no plugin and refuses one only where it
	// requires a signature, as the image webhooks do (ADR 0149 item 6).
	var verdict trust.Verdict
	var unchecked error
	policy, err := trust.NewPolicy(spec)
	switch {
	case err != nil && spec.RequireSignature:
		return pulledPlugin{}, failPlugin(ReasonTrustPolicyUnreadable, "the TrustPolicy %s requires a signature and its signers cannot be read: %v", workspaceapi.TrustPolicyName, err)
	case err != nil:
		unchecked = fmt.Errorf("the TrustPolicy %s's signers cannot be read: %w", workspaceapi.TrustPolicyName, err)
		verdict = trust.Verdict{Outcome: trust.Unsigned, Allowed: true}
	default:
		sigs, err := reg.Signatures(ctx, p.Repository, p.Digest)
		if err != nil {
			return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "read the signatures of %s: %v", p.Digest, err)
		}
		verdict = policy.Verify(p.Digest, sigs, now)
		if !verdict.Allowed {
			return pulledPlugin{}, failPlugin(ReasonPluginUntrusted, "the TrustPolicy requires a signature and %s is %s: %v", p.Digest, verdict.Outcome, verdict.Reason)
		}
	}

	if !cache.has(p.Digest) {
		if err := cache.put(p.Digest, int64(len(raw)), bytes.NewReader(raw)); err != nil {
			return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "keep the manifest: %v", err)
		}
	}
	for _, b := range append([]PluginBlob{configBlob}, layers...) {
		if cache.has(b.Digest) {
			continue
		}
		if err := pullBlob(ctx, reg, cache, p.Repository, b); err != nil {
			return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "pull the blob %s: %v", b.Digest, err)
		}
	}
	rawConfig, err := cache.read(configBlob.Digest, maxPluginConfig)
	if err != nil {
		return pulledPlugin{}, failPlugin(ReasonPluginPullFailed, "read the config: %v", err)
	}
	var config plugin.Config
	if err := json.Unmarshal(rawConfig, &config); err != nil {
		return pulledPlugin{}, failPlugin(ReasonPluginNotAPlugin, "the config is not %s: %v", plugin.MediaTypeConfig, err)
	}
	if config.Name == "" || config.Base.OSID == "" || config.Base.Architecture == "" {
		return pulledPlugin{}, failPlugin(ReasonPluginNotAPlugin, "the config names no plugin, base ID or architecture")
	}
	pulled := pulledPlugin{verdict: verdict, unchecked: unchecked, config: config, blobs: []trust.Digest{p.Digest, configBlob.Digest}}
	for _, l := range layers {
		pulled.blobs = append(pulled.blobs, l.Digest)
		if l.MediaType == plugin.MediaTypeEtcLayer {
			etc := l.Digest
			pulled.etc = &etc
		} else {
			pulled.usr = l.Digest
		}
	}
	return pulled, nil
}

func pullBlob(ctx context.Context, reg PluginRegistry, cache pluginCache, repository string, b PluginBlob) error {
	r, err := reg.Blob(ctx, repository, b)
	if err != nil {
		return err
	}
	defer r.Close()
	return cache.put(b.Digest, b.Size, r)
}

// pluginPuller pulls plugins in the background, each manifest of each
// repository once at a time, and keeps the outcome of the last pull.
type pluginPuller struct {
	reg      PluginRegistry
	policies TrustPolicyReader
	cache    pluginCache
	log      *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	pulls   map[string]*pluginPull
	running sync.WaitGroup
}

// pluginPull is a plugin's pull: whether one runs, and the outcome of the
// last that ended and when it ended.
type pluginPull struct {
	running bool
	ended   time.Time
	done    bool
	pulled  pulledPlugin
	failure *pluginFailure
}

// outcome answers the last pull of p, done false while none has ended, and
// starts one when none has run, the last failed over pluginRetry ago or
// succeeded over pluginRecheck ago. A pull runs under ctx.
func (pp *pluginPuller) outcome(ctx context.Context, p wantedPlugin) (pulledPlugin, *pluginFailure, bool) {
	key := p.Repository + "@" + p.Digest.String()
	pp.mu.Lock()
	defer pp.mu.Unlock()
	pull, ok := pp.pulls[key]
	if !ok {
		pull = &pluginPull{}
		pp.pulls[key] = pull
	}
	age := pp.now().Sub(pull.ended)
	if !pull.running && (!pull.done || pull.failure != nil && age >= pluginRetry || pull.failure == nil && age >= pluginRecheck) {
		pull.running = true
		pp.running.Go(func() {
			pulled, failure := pullPlugin(ctx, pp.reg, pp.policies, pp.cache, p, pp.now())
			if failure != nil {
				pp.log.Warn("pull a plugin", "ref", p.Ref, "reason", failure.reason, "error", failure.message)
			}
			pp.mu.Lock()
			defer pp.mu.Unlock()
			pull.running, pull.done, pull.ended, pull.pulled, pull.failure = false, true, pp.now(), pulled, failure
		})
	}
	return pull.pulled, pull.failure, pull.done
}

// last answers the outcome of p's last pull that ended, done false while none
// has; it starts no pull.
func (pp *pluginPuller) last(p wantedPlugin) (pulledPlugin, *pluginFailure, bool) {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	pull, ok := pp.pulls[p.Repository+"@"+p.Digest.String()]
	if !ok {
		return pulledPlugin{}, nil, false
	}
	return pull.pulled, pull.failure, pull.done
}

// wait waits for the pulls running to end.
func (pp *pluginPuller) wait() { pp.running.Wait() }

// busy reports whether a pull runs.
func (pp *pluginPuller) busy() bool {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	for _, pull := range pp.pulls {
		if pull.running {
			return true
		}
	}
	return false
}

// blobs answers the blobs of p's last pull that succeeded, none when it has
// not; it starts no pull.
func (pp *pluginPuller) blobs(p wantedPlugin) []trust.Digest {
	if !p.Pinned {
		return nil
	}
	pp.mu.Lock()
	defer pp.mu.Unlock()
	pull, ok := pp.pulls[p.Repository+"@"+p.Digest.String()]
	if !ok || !pull.done || pull.failure != nil {
		return nil
	}
	return pull.pulled.blobs
}

// forget drops the outcome of each pull whose blobs hold d, which left the
// cache, so the plugin is pulled again before it is used.
func (pp *pluginPuller) forget(d string) {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	for key, pull := range pp.pulls {
		if !pull.running && slices.ContainsFunc(pull.pulled.blobs, func(b trust.Digest) bool { return b.String() == d }) {
			delete(pp.pulls, key)
		}
	}
}

package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

var digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// layerTypes are the layer media types the converter takes, in the OCI image
// specification's forms (ADR 0006, ADR 0017).
var layerTypes = map[string]bool{
	"application/vnd.oci.image.layer.v1.tar":                       true,
	"application/vnd.oci.image.layer.v1.tar+gzip":                  true,
	"application/vnd.oci.image.layer.v1.tar+zstd":                  true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar":      true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar+gzip": true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar+zstd": true,
}

// compensationTimeout bounds the removal of a failed pull's staging area, so
// it runs when the pull's own bound has passed.
const compensationTimeout = 30 * time.Second

// compensating is the context of the steps that put right what a pull did
// before it failed: the pull's values, detached from its cancellation.
func compensating(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
}

func (s *service) Pull(ctx context.Context, ref Reference) error {
	// Step 1.
	if ref.Repository == "" {
		return machine.NewError(machine.ErrInvalid, "an image reference needs a repository")
	}
	if !digestForm.MatchString(string(ref.Digest)) {
		return machine.NewError(machine.ErrInvalid, "image reference %q does not name a sha256 digest", ref.Digest)
	}

	// A pull joins one running for the digest only when it brings the same
	// credentials: the outcome of a pull made with other credentials says
	// nothing about what these may read. Any other waits for it to end, and
	// then finds the image present, where its credentials are checked, or
	// pulls it itself.
	creds := RegistryCredentialsFrom(ctx).HashFor(ref.Repository)
	for {
		s.mu.Lock()
		call, running := s.pulls[ref.Digest]
		if !running {
			call = &pullCall{done: make(chan struct{}), creds: creds}
			s.pulls[ref.Digest] = call
			pullCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.pullTimeout)
			go s.run(pullCtx, cancel, ref, call)
		}
		s.mu.Unlock()
		if running && call.creds != creds {
			select {
			case <-call.done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if running && s.joined != nil {
			s.joined()
		}
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// run is the one pull of the digest. The entry leaves the map before the
// outcome is announced, so a call arriving after it finds the image listed or
// starts a pull of its own.
func (s *service) run(ctx context.Context, cancel context.CancelFunc, ref Reference, call *pullCall) {
	defer cancel()
	call.err = s.pull(ctx, ref, call)
	s.mu.Lock()
	delete(s.pulls, ref.Digest)
	s.mu.Unlock()
	close(call.done)
}

// Progress implements Service.
func (s *service) Progress(digest machine.ImageDigest) (Progress, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	call, ok := s.pulls[digest]
	if !ok {
		return Progress{}, false
	}
	return Progress{LayerBytesRead: call.read.Load(), LayerBytesTotal: call.total.Load()}, true
}

// pull runs steps 2 to 10 of ADR 0007. Nothing before the publish changes
// what the cache lists, so each failure leaves nothing visible and removes the
// staging area.
func (s *service) pull(ctx context.Context, ref Reference, call *pullCall) error {
	// Step 2.
	located, err := s.store.Locate(ctx, ref.Digest)
	switch {
	case err == nil:
		if verr := s.verifyAccess(ctx, ref); verr != nil {
			return verr
		}
		if located.Run.Joined {
			return s.replaceRun(ctx, ref)
		}
		return nil
	case !errors.Is(err, machine.ErrImageAbsent):
		return failed("look for the image in the cache", err)
	}
	// The record comes before the image: a pull that fails after it leaves a
	// record with no image, which the next pull of the image replaces.
	if err := s.provenance.Put(ctx, ref.Digest, s.pulledWith(ctx, ref)); err != nil {
		return failed("record how the image was pulled", err)
	}
	// A converter an earlier pull of the image could not end still holds the
	// conversion's identifier, under which the supervision starts no second
	// one. Pulls of one digest are one pull, so what runs under it now is left
	// over.
	if err := s.endEarlier(ctx, conversionID(ref.Digest)); err != nil {
		return failed("end the converter an earlier pull left running", err)
	}
	staging, err := s.store.Stage(ctx, ref.Digest, s.settings.OutputBytes)
	if err != nil {
		return failed("create the staging area", err)
	}
	if err := s.build(ctx, ref, staging, call); err != nil {
		if s.isLeft(staging) {
			return err
		}
		ctx, cancel := compensating(ctx)
		defer cancel()
		if removed := s.store.Discard(ctx, staging); removed != nil {
			return machine.NewError(machine.ErrFailed, "%s; the staging area could not be removed: %v", err.Reason, removed)
		}
		return err
	}
	// Step 10. The image is visible: a failure here changes nothing a caller
	// sees, and the sweep removes what is left.
	ctx, cancel := compensating(ctx)
	defer cancel()
	_ = s.store.Discard(ctx, staging)
	return nil
}

// pulledWith is the record of an image this pull makes present.
func (s *service) pulledWith(ctx context.Context, ref Reference) Pulled {
	if hash := RegistryCredentialsFrom(ctx).HashFor(ref.Repository); hash != "" {
		return Pulled{Hashes: []string{s.provenance.Key(hash)}}
	}
	return Pulled{Public: true}
}

// verifyAccess is what a pull of an image already on the node does before it
// uses it (KEP-2535). An image that came anonymously or with the node's own
// credentials, or with the credentials this pull brings, is used as it is.
// Otherwise the registry is asked, with this pull's credentials, for the
// image's manifest, and a refusal fails the pull: the credentials may not read
// what another pull's did. An accepted pull is recorded, so the registry is
// not asked again for the same credentials.
func (s *service) verifyAccess(ctx context.Context, ref Reference) *machine.Error {
	pulled, err := s.provenance.Get(ctx, ref.Digest)
	if err != nil {
		return failed("read how the image was pulled", err)
	}
	hash := RegistryCredentialsFrom(ctx).HashFor(ref.Repository)
	if hash != "" {
		hash = s.provenance.Key(hash)
	}
	if pulled.Public || (hash != "" && slices.Contains(pulled.Hashes, hash)) {
		return nil
	}
	if err := s.registry.Check(ctx, ref); err != nil {
		return failed("verify that the pull may read the image", err)
	}
	if hash == "" {
		pulled = Pulled{Public: true}
	} else {
		pulled = pulled.AddHash(hash)
	}
	if err := s.provenance.Put(ctx, ref.Digest, pulled); err != nil {
		return failed("record how the image was pulled", err)
	}
	return nil
}

// replaceRun rewrites the run part of a listed record that is in the old
// form from the image's config. The EROFS is not converted again: a Machine or
// a snapshot may hold the one listed.
func (s *service) replaceRun(ctx context.Context, ref Reference) error {
	manifest, err := s.registry.Manifest(ctx, ref, s.settings.Platform)
	if err != nil {
		return failed("fetch the manifest", err)
	}
	config, err := s.registry.Config(ctx, ref, manifest.Config)
	if err != nil {
		return failed("fetch the config", err)
	}
	run, err := runSpec(config)
	if err != nil {
		return failed("read the run configuration", err)
	}
	s.publish.Lock()
	defer s.publish.Unlock()
	if err := s.store.ReplaceRun(ctx, ref.Digest, run); err != nil {
		// The swap can have happened before the step that failed; Locate
		// says whether the record is no longer in the old form.
		if located, lerr := s.store.Locate(ctx, ref.Digest); lerr == nil && !located.Run.Joined {
			return nil
		}
		return failed("replace the image's run configuration", err)
	}
	return nil
}

// build runs steps 3 to 9.
func (s *service) build(ctx context.Context, ref Reference, staging Staging, call *pullCall) *machine.Error {
	// Step 3.
	manifest, err := s.registry.Manifest(ctx, ref, s.settings.Platform)
	if err != nil {
		return failed("fetch the manifest", err)
	}
	// Step 4.
	config, err := s.registry.Config(ctx, ref, manifest.Config)
	if err != nil {
		return failed("fetch the config", err)
	}
	run, err := runSpec(config)
	if err != nil {
		return failed("read the run configuration", err)
	}
	// Step 5.
	layers, err := s.fetchLayers(ctx, ref, staging, manifest.Layers, call)
	if err != nil {
		return failed("fetch the layers", err)
	}
	// Step 6.
	uuid := filesystemUUID(ref.Digest)
	length, err := s.convert(ctx, ref.Digest, staging, ConversionJob{FilesystemUUID: uuid, Layers: layers, NameSetBytes: s.settings.NameSetBytes})
	if err != nil {
		return failed("convert", err)
	}
	// The converter's report is untrusted: a length outside the output file is
	// refused before Seal is asked to truncate to it.
	if length == 0 || length > s.settings.OutputBytes {
		return failed("convert", fmt.Errorf("the converter reported a length of %d bytes for an output of %d", length, s.settings.OutputBytes))
	}
	// Step 7.
	verity, err := s.store.Seal(ctx, staging, length)
	if err != nil {
		return failed("seal the output", err)
	}
	// Step 8.
	record := Record{Image: ref.Digest, Run: run, Architecture: s.settings.Platform.Architecture, Converter: s.settings.Converter, UUID: uuid, Verity: verity}
	if err := s.store.Record(ctx, staging, record); err != nil {
		return failed("write the image's config and manifest", err)
	}
	// Step 9.
	s.publish.Lock()
	defer s.publish.Unlock()
	if err := s.store.Publish(ctx, staging); err != nil {
		// Publish can fail after the swap that lists the image. A pull that
		// failed leaves nothing visible, so Locate decides.
		if located, lerr := s.store.Locate(ctx, ref.Digest); lerr == nil && !located.Run.Joined {
			return nil
		} else if !errors.Is(lerr, machine.ErrImageAbsent) {
			return failed("publish the image", errors.Join(err, fmt.Errorf("locate the image after the failure: %w", lerr)))
		}
		return failed("publish the image", err)
	}
	return nil
}

// fetchLayers is step 5: a layer of a type the converter does not take fails
// the pull before any layer is read, and each layer is stored as the Registry
// verifies it.
func (s *service) fetchLayers(ctx context.Context, ref Reference, staging Staging, layers []Descriptor, call *pullCall) ([]StagedLayer, error) {
	for _, l := range layers {
		if !layerTypes[l.MediaType] {
			return nil, fmt.Errorf("layer %s has media type %q, which is not tar, tar+gzip or tar+zstd", l.Digest, l.MediaType)
		}
	}
	var total uint64
	for _, l := range layers {
		total += uint64(max(l.Size, 0))
	}
	call.total.Store(total)
	staged := make([]StagedLayer, 0, len(layers))
	for i, l := range layers {
		before := call.read.Load()
		path, err := s.fetchLayer(ctx, ref, staging, i, l, call)
		if errors.Is(err, ErrNotFromRegistry) {
			// The layer is read from its start again.
			call.read.Store(before)
			path, err = s.fetchLayer(FromRegistryAlone(ctx), ref, staging, i, l, call)
		}
		if err != nil {
			return nil, fmt.Errorf("layer %d (%s): %w", i, l.Digest, err)
		}
		staged = append(staged, StagedLayer{Path: path, MediaType: l.MediaType})
	}
	return staged, nil
}

func (s *service) fetchLayer(ctx context.Context, ref Reference, staging Staging, index int, layer Descriptor, call *pullCall) (string, error) {
	content, err := s.registry.Layer(ctx, ref, layer)
	if err != nil {
		return "", err
	}
	defer content.Close()
	return s.store.PutLayer(ctx, staging, index, &counted{r: content, n: &call.read})
}

// counted adds the bytes read through it to n.
type counted struct {
	r io.Reader
	n *atomic.Uint64
}

// Read implements io.Reader.
func (c *counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(uint64(n))
	return n, err
}

// runSpec is the config's run part: the entrypoint, the command and the user
// apart, and the environment as a map.
func runSpec(c Config) (machine.ImageRun, error) {
	spec := machine.ImageRun{
		Entrypoint: slices.Clone(c.Entrypoint),
		Cmd:        slices.Clone(c.Cmd),
		WorkingDir: c.WorkingDir,
		User:       c.User,
	}
	if len(c.Env) > 0 {
		spec.Env = make(map[string]string, len(c.Env))
	}
	for _, entry := range c.Env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return machine.ImageRun{}, fmt.Errorf("environment entry %q is not NAME=value", entry)
		}
		spec.Env[name] = value
	}
	return spec, nil
}

// failed is the outcome of a pull whose step failed.
func failed(step string, err error) *machine.Error {
	return machine.NewError(machine.ErrFailed, "%s: %v", step, err)
}

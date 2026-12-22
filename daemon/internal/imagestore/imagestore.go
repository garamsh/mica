// Package imagestore is micad's Image Store: the node image cache as one OCI
// image layout on disk, with fs-verity on every EROFS file. A pull works in a
// staging area outside the layout and becomes visible by one swap of
// index.json (ADR 0007); Locate measures the file against the digest recorded
// when it was sealed before it answers (ADR 0008).
package imagestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/machine"
)

var _ image.Store = (*Store)(nil)

// Store is the image cache in one directory. Stage, PutLayer, Seal, Record
// and Discard are safe to call for different pulls at once; Publish is
// serialized by the caller, and Sweep runs before any other call.
type Store struct {
	dir string

	// mode is how the cache keeps an image's file from changing, and rehash
	// whether DigestAtPull measures the file again at every Locate.
	mode   Integrity
	rehash bool

	// fault is the seam of the tests: it is asked before each step of Publish
	// and may fail it. It is nil in production.
	fault func(step string) error

	// clock tells the time Publish records for an image.
	clock machine.WallClock

	// swap is held by Publish from its first blob move to the swap of
	// index.json, and by Remove throughout: both read the index, rewrite it
	// and move or delete the blobs it lists.
	swap sync.Mutex

	mu     sync.Mutex
	stages map[string]*stage
}

// stage is what the Store holds of one staging area between its calls.
type stage struct {
	image  machine.ImageDigest
	sealed *sealed
	record *recorded
}

type sealed struct {
	hex  string
	size int64
	// verity is the fs-verity digest, or in DigestAtPull the SHA-256 as
	// "sha256:<hex>", and mtime the file's modification time then.
	verity string
	mtime  time.Time
}

type recorded struct {
	configHex    string
	manifestHex  string
	manifestSize int64
}

// New opens the image cache in dir, creating the layout when dir holds none.
// In FSVerity, the default, it fails when the file system under dir cannot
// hold fs-verity files (ADR 0008). In DigestAtPull it fails when a directory
// of the cache can be written by another user (ADR 0171). Publish records the
// time clock tells.
func New(dir string, clock machine.WallClock, options ...Option) (*Store, error) {
	s := &Store{dir: dir, clock: clock, mode: FSVerity, stages: make(map[string]*stage)}
	for _, o := range options {
		o(s)
	}
	if !s.mode.Valid() {
		return nil, fmt.Errorf("the image cache's integrity %q is not one of %q and %q", s.mode, FSVerity, DigestAtPull)
	}
	for _, d := range []string{s.blobsDir(), s.stagingDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create the image cache: %w", err)
		}
	}
	if err := s.createIfAbsent(filepath.Join(dir, "oci-layout"), []byte(layoutVersionContent)); err != nil {
		return nil, fmt.Errorf("create the image cache: %w", err)
	}
	empty := []byte(`{"schemaVersion":2,"mediaType":"` + ociIndexType + `","manifests":[]}`)
	if err := s.createIfAbsent(s.indexPath(), empty); err != nil {
		return nil, fmt.Errorf("create the image cache: %w", err)
	}
	if s.mode == DigestAtPull {
		// No repair of modes: a changed mode is what Locate refuses.
		if err := s.requireImagesDirs(); err != nil {
			return nil, fmt.Errorf("the image cache at %s cannot be trusted under %s, so micad will not start: %w", dir, DigestAtPull, err)
		}
		return s, nil
	}
	if err := s.repairImageModes(); err != nil {
		return nil, fmt.Errorf("set the mode of the cache's images: %w", err)
	}
	if err := s.probeVerity(); err != nil {
		return nil, fmt.Errorf("the image cache at %s cannot hold fs-verity files, so micad will not start; it has to be on ext4 or f2fs with the verity feature, or on btrfs, such as the ext4 in a file mica host image-cache mounts there (ADR 0087); on a node whose kernel has no fs-verity, the operator may set image_store.integrity to %q (ADR 0171): %w", dir, DigestAtPull, err)
	}
	return s, nil
}

// repairImageModes gives every listed image the mode of a published one, so a
// cache published before the mode was set starts Machines too. An image whose
// manifest or file is absent is left for Locate and Sweep to report.
func (s *Store) repairImageModes() error {
	idx, err := s.readIndex()
	if err != nil {
		return err
	}
	for _, entry := range idx.Manifests {
		var m manifest
		if err := s.readBlob(entry, &m); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("read the manifest %s: %w", entry.Digest, err)
		}
		for _, l := range m.Layers {
			h, err := hexOf(l.Digest)
			if err != nil {
				return err
			}
			if err := os.Chmod(s.blobPath(h), imageMode); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// createIfAbsent writes the file durably when there is none.
func (s *Store) createIfAbsent(path string, content []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := replaceFile(path, content, noFault); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// probeVerity enables fs-verity on a file of the cache's own file system and
// removes it.
func (s *Store) probeVerity() error {
	probe, err := os.CreateTemp(s.stagingDir(), "verity-probe-")
	if err != nil {
		return err
	}
	defer os.Remove(probe.Name())
	_, werr := probe.Write(make([]byte, verityBlockSize))
	serr := probe.Sync()
	if err := errors.Join(werr, serr, probe.Close()); err != nil {
		return err
	}
	return enableVerity(probe.Name())
}

// Locate implements machine.ImageStore. The file's digest is measured on
// every call, so the file of an image whose bytes or verity state differ from
// what Seal recorded is never returned.
func (s *Store) Locate(ctx context.Context, digest machine.ImageDigest) (machine.LocatedImage, error) {
	if err := ctx.Err(); err != nil {
		return machine.LocatedImage{}, err
	}
	idx, err := s.readIndex()
	if err != nil {
		return machine.LocatedImage{}, err
	}
	entry, ok := idx.find(digest)
	if !ok {
		return machine.LocatedImage{}, machine.ErrImageAbsent
	}
	var m manifest
	if err := s.readBlob(entry, &m); err != nil {
		return machine.LocatedImage{}, fmt.Errorf("image %s: read the manifest: %w", digest, err)
	}
	if m.ArtifactType != machineImageType || len(m.Layers) != 1 || m.Layers[0].MediaType != machineImageFilesys {
		return machine.LocatedImage{}, fmt.Errorf("image %s: the manifest %s is not a MachineImage", digest, entry.Digest)
	}
	var c config
	if err := s.readBlob(m.Config, &c); err != nil {
		return machine.LocatedImage{}, fmt.Errorf("image %s: read the config: %w", digest, err)
	}
	layer := m.Layers[0]
	h, err := hexOf(layer.Digest)
	if err != nil {
		return machine.LocatedImage{}, fmt.Errorf("image %s: %w", digest, err)
	}
	path := s.blobPath(h)
	if have := modeOf(layer); have != s.mode {
		return machine.LocatedImage{}, fmt.Errorf("image %s was pulled under the integrity mode %q and this cache is in %q; remove the image and pull it again (micad removes nothing by itself)", digest, have, s.mode)
	}
	if s.mode == DigestAtPull {
		if err := s.checkDigestAtPull(path, layer, h); err != nil {
			return machine.LocatedImage{}, fmt.Errorf("image %s: the file %s fails the %s check: %w; remove the image and pull it again (micad removes nothing by itself)", digest, path, DigestAtPull, err)
		}
		return machine.LocatedImage{Path: path, UUID: c.UUID, Run: c.Run.run()}, nil
	}
	want := layer.Annotations[verityAnnotation]
	got, err := measureVerity(path)
	if err != nil {
		return machine.LocatedImage{}, fmt.Errorf("image %s: the file %s fails the fs-verity check: %w", digest, path, err)
	}
	if got != want {
		return machine.LocatedImage{}, fmt.Errorf("image %s: the file %s has the fs-verity digest %s, recorded as %s", digest, path, got, want)
	}
	return machine.LocatedImage{Path: path, UUID: c.UUID, Run: c.Run.run()}, nil
}

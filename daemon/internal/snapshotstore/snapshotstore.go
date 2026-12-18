// Package snapshotstore is mvmd's Snapshot Store: the node's snapshots as OCI
// artifacts in one OCI Image Layout directory (ADR 0118 item 8). A snapshot is
// a manifest of ArtifactType, named in index.json by its identifier, whose
// config blob is the snapshot's record and whose layers are fixed-size chunks
// of the Driver's state files and of the root disk, each a blob named by its
// digest. A blob two snapshots hold alike is stored once, and is deleted with
// the last snapshot that holds it.
package snapshotstore

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

var _ machine.SnapshotStore = (*Store)(nil)

const (
	layoutName   = "oci-layout"
	indexName    = "index.json"
	blobsName    = "blobs"
	stagingName  = "staging"
	unpackedName = "unpacked"
	diskName     = "root.disk"
	stateName    = "state"
	// legacyRecordName is the record of a snapshot directory from before the
	// layout.
	legacyRecordName = "record.json"
)

// Store is the snapshots of a node in one OCI Image Layout directory. Put, Get,
// Record, Resolve, List and Remove are safe to call at once, for the same
// snapshot too: the index decides a race, and a blob a Put is writing is never
// collected. One process holds the directory at a time.
type Store struct {
	dir string

	// mu orders the index's reads and writes, the collection of blobs and
	// pending.
	mu sync.Mutex
	// pending counts, for each blob digest, the Puts in progress that hold
	// it, so a Remove does not collect a blob before its manifest is indexed.
	pending map[string]int

	// fault is the seam of the tests: it is asked before each step of Put
	// and Remove and may fail it. It is nil in production.
	fault func(step string) error
}

// New opens the snapshots in dir as an OCI Image Layout, creating it when it is
// not there. Nothing else uses the directory yet, so it empties staging, takes
// in each snapshot directory left from before the layout, and deletes the blobs
// and unpacked files no indexed snapshot holds, which a crash leaves.
func New(dir string) (*Store, error) {
	s := &Store{dir: dir, pending: make(map[string]int)}
	if err := s.create(); err != nil {
		return nil, fmt.Errorf("create the snapshot store: %w", err)
	}
	if err := s.migrate(context.Background()); err != nil {
		return nil, fmt.Errorf("take in the snapshots from before the layout: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.collect(); err != nil {
		return nil, fmt.Errorf("reclaim what a crash left: %w", err)
	}
	return s, nil
}

func (s *Store) create() error {
	for _, d := range []string{s.stagingDir(), s.blobsDir(), s.unpackedDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	left, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return err
	}
	for _, e := range left {
		if err := os.RemoveAll(filepath.Join(s.stagingDir(), e.Name())); err != nil {
			return err
		}
	}
	layout, err := json.Marshal(map[string]string{"imageLayoutVersion": layoutVersion})
	if err != nil {
		return err
	}
	if err := s.writeIfAbsent(layoutName, layout); err != nil {
		return err
	}
	empty, err := json.Marshal(index{SchemaVersion: 2, MediaType: indexMediaType, Manifests: []descriptor{}})
	if err != nil {
		return err
	}
	if err := s.writeIfAbsent(indexName, empty); err != nil {
		return err
	}
	return errors.Join(syncDir(s.dir), syncDir(filepath.Dir(s.dir)))
}

// writeIfAbsent publishes content as the file name of the layout when there is
// none.
func (s *Store) writeIfAbsent(name string, content []byte) error {
	if _, err := os.Lstat(filepath.Join(s.dir, name)); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.publishFile(name, content)
}

// publishFile replaces the layout's file name with content by one rename.
func (s *Store) publishFile(name string, content []byte) error {
	tmp, err := s.newStagingPath("file-")
	if err != nil {
		return err
	}
	if err := writeFileSync(tmp, content, 0o600); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, name)); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return syncDir(s.dir)
}

func (s *Store) stagingDir() string  { return filepath.Join(s.dir, stagingName) }
func (s *Store) blobsDir() string    { return filepath.Join(s.dir, blobsName, "sha256") }
func (s *Store) unpackedDir() string { return filepath.Join(s.dir, unpackedName) }

// blobPath returns the path of the blob of a digest, or refuses a digest that is
// not a SHA-256 one.
func (s *Store) blobPath(digest string) (string, error) {
	h, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.blobsDir(), h), nil
}

// step asks the test seam, when there is one, whether the step fails.
func (s *Store) step(name string) error {
	if s.fault == nil {
		return nil
	}
	return s.fault(name)
}

// newStagingPath returns the path of a new, unused name in staging.
func (s *Store) newStagingPath(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return filepath.Join(s.stagingDir(), prefix+hex.EncodeToString(raw)), nil
}

// readIndex reads index.json. The caller holds mu.
func (s *Store) readIndex() (index, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, indexName))
	if err != nil {
		return index{}, err
	}
	var idx index
	if err := json.Unmarshal(raw, &idx); err != nil {
		return index{}, fmt.Errorf("read %s: %w", indexName, err)
	}
	return idx, nil
}

// writeIndex publishes idx as index.json. The caller holds mu.
func (s *Store) writeIndex(idx index) error {
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return s.publishFile(indexName, raw)
}

// find returns the index's descriptor of the snapshot id.
func find(idx index, id machine.SnapshotID) (descriptor, bool) {
	for _, d := range idx.Manifests {
		if d.Annotations[annotationRefName] == string(id) {
			return d, true
		}
	}
	return descriptor{}, false
}

// lookup returns the index's descriptor of the snapshot id, or
// ErrSnapshotAbsent.
func (s *Store) lookup(id machine.SnapshotID) (descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.readIndex()
	if err != nil {
		return descriptor{}, err
	}
	d, ok := find(idx, id)
	if !ok {
		return descriptor{}, machine.ErrSnapshotAbsent
	}
	return d, nil
}

// readBlob returns the blob of a descriptor after checking that it is the
// length and has the digest the descriptor gives, so a damaged blob is refused
// and never read as the snapshot.
func (s *Store) readBlob(d descriptor) ([]byte, error) {
	path, err := s.blobPath(d.Digest)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != d.Size || digestOf(raw) != d.Digest {
		return nil, fmt.Errorf("blob %s does not match its digest", d.Digest)
	}
	return raw, nil
}

// open reads and checks the manifest a descriptor names and the record in its
// config blob, and that the record is of the snapshot id.
func (s *Store) open(d descriptor, id machine.SnapshotID) (manifest, machine.Snapshot, record, error) {
	raw, err := s.readBlob(d)
	if err != nil {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: read the manifest: %w", id, err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: read the manifest: %w", id, err)
	}
	if m.ArtifactType != ArtifactType || m.Config.MediaType != ConfigMediaType {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: the manifest is of artifact type %q, this store reads %q", id, m.ArtifactType, ArtifactType)
	}
	raw, err = s.readBlob(m.Config)
	if err != nil {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: read the config: %w", id, err)
	}
	snapshot, rec, err := decodeRecord(raw, recordVersion)
	if err != nil {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: read the config: %w", id, err)
	}
	if snapshot.ID != id {
		return manifest{}, machine.Snapshot{}, record{}, fmt.Errorf("snapshot %q: its config is of %q", id, snapshot.ID)
	}
	snapshot.Digest = d.Digest
	return m, snapshot, rec, nil
}

// Record implements machine.SnapshotStore.
func (s *Store) Record(ctx context.Context, id machine.SnapshotID) (machine.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return machine.Snapshot{}, err
	}
	d, err := s.lookup(id)
	if err != nil {
		return machine.Snapshot{}, err
	}
	_, snapshot, _, err := s.open(d, id)
	return snapshot, err
}

// Resolve implements machine.SnapshotStore.
func (s *Store) Resolve(ctx context.Context, digest string) (machine.SnapshotID, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.readIndex()
	if err != nil {
		return "", err
	}
	for _, d := range idx.Manifests {
		if d.Digest == digest {
			return machine.SnapshotID(d.Annotations[annotationRefName]), nil
		}
	}
	return "", machine.ErrSnapshotAbsent
}

// Get implements machine.SnapshotStore. The files are unpacked from the blobs,
// each checked against its digest, into a directory of unpacked named by the
// manifest's digest, once: a later Get of the snapshot returns the same files,
// and Remove deletes them with the snapshot. A state file named in indexed is
// not unpacked: its StateIndex is written beside where it would be, and its
// chunks are made readable to every user, since the page server reads them as
// the Machine's user through binds of the files alone (ADR 0177). Nothing checks
// those chunks here; the page server checks each before it serves a page of it.
func (s *Store) Get(ctx context.Context, id machine.SnapshotID, indexed ...string) (machine.Snapshot, machine.SnapshotFiles, error) {
	if err := ctx.Err(); err != nil {
		return machine.Snapshot{}, machine.SnapshotFiles{}, err
	}
	d, err := s.lookup(id)
	if err != nil {
		return machine.Snapshot{}, machine.SnapshotFiles{}, err
	}
	m, snapshot, rec, err := s.open(d, id)
	if err != nil {
		return machine.Snapshot{}, machine.SnapshotFiles{}, err
	}
	h, err := digestHex(d.Digest)
	if err != nil {
		return machine.Snapshot{}, machine.SnapshotFiles{}, err
	}
	dir := filepath.Join(s.unpackedDir(), h)
	if err := s.unpack(ctx, dir, m, rec, indexed); err != nil {
		return machine.Snapshot{}, machine.SnapshotFiles{}, fmt.Errorf("snapshot %q: unpack: %w", id, err)
	}
	files := machine.SnapshotFiles{RootDisk: filepath.Join(dir, diskName)}
	for _, name := range rec.State {
		files.State = append(files.State, filepath.Join(dir, stateName, name))
	}
	return snapshot, files, nil
}

// List implements machine.SnapshotStore. A snapshot whose manifest or config
// cannot be read fails the listing, since a node holding one is not in a state
// a client can reconcile against.
func (s *Store) List(ctx context.Context) ([]machine.SnapshotInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	idx, err := s.readIndex()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]machine.SnapshotInfo, 0, len(idx.Manifests))
	for _, d := range idx.Manifests {
		id := machine.SnapshotID(d.Annotations[annotationRefName])
		m, snapshot, _, err := s.open(d, id)
		if errors.Is(err, os.ErrNotExist) {
			// Removed since the index was read.
			continue
		}
		if err != nil {
			return nil, err
		}
		size, err := s.occupiedBy(d, m)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("measure snapshot %q: %w", id, err)
		}
		out = append(out, machine.SnapshotInfo{Snapshot: snapshot, SizeBytes: size})
	}
	slices.SortFunc(out, func(a, b machine.SnapshotInfo) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return out, nil
}

// occupiedBy is the disk space of the blobs the snapshot holds, each counted
// once, and of its unpacked files. A blob it shares with another snapshot is
// counted in each.
func (s *Store) occupiedBy(d descriptor, m manifest) (uint64, error) {
	seen := map[string]bool{}
	var total uint64
	for _, b := range append([]descriptor{d, m.Config}, m.Layers...) {
		if seen[b.Digest] {
			continue
		}
		seen[b.Digest] = true
		path, err := s.blobPath(b.Digest)
		if err != nil {
			return 0, err
		}
		n, err := occupied(path)
		if err != nil {
			return 0, err
		}
		total += n
	}
	h, err := digestHex(d.Digest)
	if err != nil {
		return 0, err
	}
	n, err := occupied(filepath.Join(s.unpackedDir(), h))
	if errors.Is(err, os.ErrNotExist) {
		return total, nil
	}
	return total + n, err
}

// Remove implements machine.SnapshotStore. The snapshot stops being visible in
// one write of the index; then every blob and unpacked file no other snapshot
// holds is deleted. A failure of the deletion returns its error with the
// snapshot already gone, and the next Remove or New deletes them.
func (s *Store) Remove(ctx context.Context, id machine.SnapshotID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.step("retire"); err != nil {
		return err
	}
	idx, err := s.readIndex()
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(idx.Manifests), func(d descriptor) bool { return d.Annotations[annotationRefName] == string(id) })
	if len(kept) != len(idx.Manifests) {
		idx.Manifests = kept
		if err := s.writeIndex(idx); err != nil {
			return err
		}
	}
	if err := s.step("collect"); err != nil {
		return err
	}
	return s.collect()
}

// collect deletes every blob that no indexed manifest and no Put in progress
// holds, and every unpacked directory of a manifest no longer indexed. A
// manifest that cannot be read stops it before it deletes anything, so a
// damaged snapshot never costs another one its blobs. The caller holds mu.
func (s *Store) collect() error {
	idx, err := s.readIndex()
	if err != nil {
		return err
	}
	held := make(map[string]bool, len(s.pending))
	for digest := range s.pending {
		held[digest] = true
	}
	unpacked := map[string]bool{}
	for _, d := range idx.Manifests {
		raw, err := s.readBlob(d)
		if err != nil {
			return fmt.Errorf("read the manifest of %q: %w", d.Annotations[annotationRefName], err)
		}
		var m manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("read the manifest of %q: %w", d.Annotations[annotationRefName], err)
		}
		held[d.Digest], held[m.Config.Digest] = true, true
		for _, l := range m.Layers {
			held[l.Digest] = true
		}
		if h, err := digestHex(d.Digest); err == nil {
			unpacked[h] = true
		}
	}
	blobs, err := os.ReadDir(s.blobsDir())
	if err != nil {
		return err
	}
	for _, b := range blobs {
		if held["sha256:"+b.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(s.blobsDir(), b.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	dirs, err := os.ReadDir(s.unpackedDir())
	if err != nil {
		return err
	}
	for _, e := range dirs {
		if unpacked[e.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.unpackedDir(), e.Name())); err != nil {
			return err
		}
	}
	return errors.Join(syncDir(s.blobsDir()), syncDir(s.unpackedDir()))
}

// unpack writes the snapshot's files into dir. When dir is not there it is
// built in staging, each chunk checked against its digest, and published by one
// rename. When it is, an entry it lacks, a file a Get with another indexed list
// left out, is built in staging and renamed into it.
func (s *Store) unpack(ctx context.Context, dir string, m manifest, rec record, indexed []string) error {
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return s.unpackNew(ctx, dir, m, rec, indexed)
	} else if err != nil {
		return err
	}
	for _, c := range rec.Contents {
		path := filepath.Join(dir, entryName(c, indexed))
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tmp, err := s.newStagingPath("entry-")
		if err != nil {
			return err
		}
		if err := s.writeEntry(ctx, tmp, m, c, slices.Contains(indexed, c.Name)); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
		if err := os.Rename(tmp, path); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) unpackNew(ctx context.Context, dir string, m manifest, rec record, indexed []string) error {
	stage, err := s.newStagingPath("unpack-")
	if err != nil {
		return err
	}
	if err := s.build(ctx, stage, m, rec, indexed); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	switch err := os.Rename(stage, dir); {
	case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST):
		// Another Get unpacked the same snapshot first; an entry it left out
		// is made by the next pass.
		if err := os.RemoveAll(stage); err != nil {
			return err
		}
		return s.unpack(ctx, dir, m, rec, indexed)
	case err != nil:
		return errors.Join(err, os.RemoveAll(stage))
	}
	return syncDir(s.unpackedDir())
}

// stateMode is the mode of an unpacked state file and of a state index, which
// are never written again: a restoring Machine's VMM, a user of its own, reads
// them through the read-only bind of its root (ADR 0031). The root disk stays
// 0600.
const stateMode = 0o444

// entryName is where in an unpacked directory a content of the record is: the
// root disk, a state file, or, for a state file named in indexed, its index.
func entryName(c recordContent, indexed []string) string {
	switch {
	case c.MediaType == DiskMediaType:
		return diskName
	case slices.Contains(indexed, c.Name):
		return filepath.Join(stateName, c.Name+machine.StateIndexSuffix)
	}
	return filepath.Join(stateName, c.Name)
}

// build writes every entry of the record's contents into stage.
func (s *Store) build(ctx context.Context, stage string, m manifest, rec record, indexed []string) error {
	if err := os.MkdirAll(filepath.Join(stage, stateName), 0o700); err != nil {
		return err
	}
	for _, l := range m.Layers {
		if !slices.ContainsFunc(rec.Contents, func(c recordContent) bool {
			return c.MediaType == l.MediaType && c.Name == l.Annotations[annotationFile]
		}) {
			return fmt.Errorf("chunk %s is of no file of the snapshot", l.Digest)
		}
	}
	for _, c := range rec.Contents {
		if err := s.writeEntry(ctx, filepath.Join(stage, entryName(c, indexed)), m, c, slices.Contains(indexed, c.Name)); err != nil {
			return err
		}
	}
	return errors.Join(syncDir(filepath.Join(stage, stateName)), syncDir(stage))
}

// layersOf returns the chunks of the content c, by offset.
func layersOf(m manifest, c recordContent) ([]descriptor, []int64, error) {
	var layers []descriptor
	var offsets []int64
	for _, l := range m.Layers {
		if l.MediaType != c.MediaType || l.Annotations[annotationFile] != c.Name {
			continue
		}
		off, err := strconv.ParseInt(l.Annotations[annotationOffset], 10, 64)
		if err != nil || off < 0 || l.Size < 0 || off > c.SizeBytes-l.Size {
			return nil, nil, fmt.Errorf("chunk %s has no offset inside its file", l.Digest)
		}
		layers, offsets = append(layers, l), append(offsets, off)
	}
	return layers, offsets, nil
}

// writeEntry writes the content c at path, which must not exist: the file at
// its length with each chunk at its offset and a hole where none is stored, or,
// when index is set, the file's StateIndex.
func (s *Store) writeEntry(ctx context.Context, path string, m manifest, c recordContent, index bool) error {
	layers, offsets, err := layersOf(m, c)
	if err != nil {
		return err
	}
	if index {
		return s.writeStateIndex(path, c, layers, offsets)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(c.SizeBytes); err != nil {
		return err
	}
	for i, l := range layers {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := s.readBlob(l)
		if err != nil {
			return err
		}
		if _, err := f.WriteAt(raw, offsets[i]); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if c.MediaType == StateMediaType {
		return f.Chmod(stateMode)
	}
	return nil
}

// writeStateIndex writes the StateIndex of the state file c at path and makes each
// of its chunks readable to every user (see Get).
func (s *Store) writeStateIndex(path string, c recordContent, layers []descriptor, offsets []int64) error {
	idx := machine.StateIndex{SizeBytes: c.SizeBytes, Chunks: []machine.StateChunk{}}
	for i, l := range layers {
		h, err := digestHex(l.Digest)
		if err != nil {
			return err
		}
		blob := filepath.Join(s.blobsDir(), h)
		if err := os.Chmod(blob, stateMode); err != nil {
			return fmt.Errorf("make chunk %s readable: %w", l.Digest, err)
		}
		idx.Chunks = append(idx.Chunks, machine.StateChunk{Offset: offsets[i], SizeBytes: l.Size, SHA256: h, Path: blob})
	}
	slices.SortFunc(idx.Chunks, func(a, b machine.StateChunk) int { return cmp.Compare(a.Offset, b.Offset) })
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return writeFileSync(path, raw, stateMode)
}

// writeFileSync creates the file with content and mode and syncs it. The file
// must not exist.
func writeFileSync(path string, content []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Sync(); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// syncDir flushes the directory's entries, which a sync of the files in it
// does not (fsync(2)).
func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

package snapshotstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Put implements machine.SnapshotStore. Each file is cut into chunks of
// ChunkBytes, a chunk that is all zeros is left out, and a chunk is written as
// a blob only when no blob of its digest is there. The config and the manifest
// follow, and the snapshot becomes visible by one write of the index, so a
// crash leaves the whole snapshot or none, and New deletes the blobs it left.
// After the index is written the state files are deleted from where the Driver
// wrote them; a failure leaves them there.
func (s *Store) Put(ctx context.Context, snapshot machine.Snapshot, files machine.SnapshotFiles) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	names, err := stateNames(files.State)
	if err != nil {
		return err
	}
	// A cheap answer before the disk is read; the write of the index is the one
	// that decides.
	if _, err := s.lookup(snapshot.ID); err == nil {
		return machine.ErrSnapshotExists
	} else if !errors.Is(err, machine.ErrSnapshotAbsent) {
		return err
	}
	p := &put{store: s, ctx: ctx}
	err = p.build(snapshot, files, names)
	s.mu.Lock()
	for _, d := range p.held {
		if s.pending[d]--; s.pending[d] == 0 {
			delete(s.pending, d)
		}
	}
	if err != nil {
		err = errors.Join(err, s.collect())
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, path := range files.State {
		// A file left here is written over by the Machine's next Snapshot and
		// removed with its run directory.
		_ = os.Remove(path)
	}
	return nil
}

// put is one Put in progress.
type put struct {
	store *Store
	ctx   context.Context
	// held is every blob digest the Put has counted in the store's pending.
	held []string
}

func (p *put) build(snapshot machine.Snapshot, files machine.SnapshotFiles, names []string) error {
	s := p.store
	var layers []descriptor
	var contents []recordContent
	for i, path := range files.State {
		size, chunks, err := p.chunks(path, StateMediaType, names[i])
		if err != nil {
			return fmt.Errorf("take in the state file %s: %w", names[i], err)
		}
		layers = append(layers, chunks...)
		contents = append(contents, recordContent{Name: names[i], MediaType: StateMediaType, SizeBytes: size})
	}
	size, chunks, err := p.chunks(files.RootDisk, DiskMediaType, diskName)
	if err != nil {
		return fmt.Errorf("take in the root disk: %w", err)
	}
	layers = append(layers, chunks...)
	contents = append(contents, recordContent{Name: diskName, MediaType: DiskMediaType, SizeBytes: size})

	config, err := encodeRecord(snapshot, names, contents)
	if err != nil {
		return err
	}
	configDesc, err := p.blob(ConfigMediaType, config)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(manifest{SchemaVersion: 2, MediaType: manifestMediaType, ArtifactType: ArtifactType, Config: configDesc, Layers: layers})
	if err != nil {
		return err
	}
	manifestDesc, err := p.blob(manifestMediaType, raw)
	if err != nil {
		return err
	}
	if err := syncDir(s.blobsDir()); err != nil {
		return err
	}
	if err := s.step("publish"); err != nil {
		return err
	}
	manifestDesc.ArtifactType = ArtifactType
	manifestDesc.Annotations = map[string]string{annotationRefName: string(snapshot.ID)}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.readIndex()
	if err != nil {
		return err
	}
	if _, ok := find(idx, snapshot.ID); ok {
		return machine.ErrSnapshotExists
	}
	idx.Manifests = append(idx.Manifests, manifestDesc)
	return s.writeIndex(idx)
}

// chunks cuts the regular file at path into chunks and stores each that holds a
// non-zero byte. Only the data extents the file reports (SEEK_DATA) are read,
// so a sparse disk's holes cost nothing.
func (p *put) chunks(path, mediaType, name string) (int64, []descriptor, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, nil, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil, fmt.Errorf("%s is not a regular file", path)
	}
	size := info.Size()
	buf := make([]byte, ChunkBytes)
	var out []descriptor
	for off := int64(0); off < size; {
		if err := p.ctx.Err(); err != nil {
			return 0, nil, err
		}
		data, err := f.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) {
			break
		}
		if err != nil {
			return 0, nil, err
		}
		start := data - data%ChunkBytes
		n, err := f.ReadAt(buf[:min(ChunkBytes, size-start)], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, nil, err
		}
		chunk := buf[:n]
		off = start + ChunkBytes
		if isZero(chunk) {
			continue
		}
		d, err := p.blob(mediaType, chunk)
		if err != nil {
			return 0, nil, err
		}
		d.Annotations = map[string]string{annotationFile: name, annotationOffset: strconv.FormatInt(start, 10)}
		out = append(out, d)
	}
	return size, out, nil
}

// blob stores content as the blob of its digest unless that blob is there,
// counting the digest in the store's pending first so no Remove collects it
// before the manifest that holds it is indexed.
func (p *put) blob(mediaType string, content []byte) (descriptor, error) {
	s := p.store
	d := descriptor{MediaType: mediaType, Digest: digestOf(content), Size: int64(len(content))}
	path, err := s.blobPath(d.Digest)
	if err != nil {
		return descriptor{}, err
	}
	s.mu.Lock()
	s.pending[d.Digest]++
	p.held = append(p.held, d.Digest)
	_, statErr := os.Lstat(path)
	s.mu.Unlock()
	if statErr == nil {
		return d, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return descriptor{}, statErr
	}
	if err := s.step("write-blob"); err != nil {
		return descriptor{}, err
	}
	tmp, err := s.newStagingPath("blob-")
	if err != nil {
		return descriptor{}, err
	}
	if err := writeFileSync(tmp, content, 0o600); err != nil {
		return descriptor{}, errors.Join(err, os.Remove(tmp))
	}
	// Two Puts that write one blob at once write the same bytes, so the later
	// rename replaces it with itself.
	if err := os.Rename(tmp, path); err != nil {
		return descriptor{}, errors.Join(err, os.Remove(tmp))
	}
	return d, nil
}

func isZero(b []byte) bool {
	return len(bytes.TrimLeft(b, "\x00")) == 0
}

// stateNames returns the name each state file takes inside the snapshot, its
// own, and refuses two files of one name.
func stateNames(paths []string) ([]string, error) {
	names := make([]string, 0, len(paths))
	for _, path := range paths {
		name := filepath.Base(path)
		if err := checkName(name); err != nil {
			return nil, err
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("two state files are named %q", name)
		}
		names = append(names, name)
	}
	return names, nil
}

// legacyDir is the name of a snapshot directory from before the layout: the
// SHA-256 of the identifier, in hex.
var legacyDir = regexp.MustCompile(`^[0-9a-f]{64}$`)

// migrate takes each snapshot directory from before the layout into it, by a
// Put of its record and files, and deletes the directory. A directory whose
// snapshot the index already holds was taken in before a crash.
func (s *Store) migrate(ctx context.Context) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !legacyDir.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(s.dir, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, legacyRecordName))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		snapshot, rec, err := decodeRecord(raw, legacyRecordVersion)
		if err != nil {
			return fmt.Errorf("read the record in %s: %w", e.Name(), err)
		}
		files := machine.SnapshotFiles{RootDisk: filepath.Join(dir, diskName)}
		for _, name := range rec.State {
			files.State = append(files.State, filepath.Join(dir, stateName, name))
		}
		if err := s.Put(ctx, snapshot, files); err != nil && !errors.Is(err, machine.ErrSnapshotExists) {
			return fmt.Errorf("take in snapshot %q: %w", snapshot.ID, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return syncDir(s.dir)
}

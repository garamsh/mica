// Package pageserver serves a restored guest's memory from the chunks of its
// snapshot, a page at a time, as the guest first touches it (ADR 0177). It holds
// what a page fault is answered with: the memory file as its chunks, the guest
// regions the VMM maps it at, and the loop that answers each fault. The kernel's
// side, userfaultfd and the VMM's handshake, is behind Faults.
package pageserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Chunk is a stored piece of the memory file: Size bytes at Offset, held from
// its start by the file at Path, whose SHA-256, in hex, is SHA256.
type Chunk struct {
	Offset, Size int64
	SHA256       string
	Path         string
}

// Memory is the memory file as its chunks. A range no chunk covers is zero, as
// the snapshot store leaves a chunk of zeros unstored.
type Memory struct {
	size   int64
	chunks []Chunk

	mu sync.Mutex
	// open holds each chunk's file once its digest was read and matched. A
	// chunk is opened and checked whole the first time a page of it is asked
	// for, so no page of a damaged chunk reaches the guest, and a chunk no
	// fault reaches is never read.
	open []*os.File
}

// NewMemory returns the memory file of size bytes made of chunks, which are
// refused unless they are in order, apart, inside the file and named by a
// SHA-256 digest. No chunk is read yet.
func NewMemory(size int64, chunks []Chunk) (*Memory, error) {
	if size <= 0 {
		return nil, fmt.Errorf("the memory file is %d bytes", size)
	}
	var end int64
	for i, c := range chunks {
		if c.Size <= 0 || c.Offset < end || c.Offset > size-c.Size {
			return nil, fmt.Errorf("chunk %d (%d bytes at %d) is empty, overlaps the one before it or ends past the file's %d bytes", i, c.Size, c.Offset, size)
		}
		if raw, err := hex.DecodeString(c.SHA256); err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("chunk %d is named by %q, not a SHA-256 digest in hex", i, c.SHA256)
		}
		if c.Path == "" {
			return nil, fmt.Errorf("chunk %d has no file", i)
		}
		end = c.Offset + c.Size
	}
	return &Memory{size: size, chunks: slices.Clone(chunks), open: make([]*os.File, len(chunks))}, nil
}

// LoadIndex reads the memory file's chunk index the snapshot store wrote
// (machine.StateIndex) and returns the memory with each chunk at the file
// named by its digest in dir, where the page server's root holds it.
func LoadIndex(index, dir string) (*Memory, error) {
	raw, err := os.ReadFile(index)
	if err != nil {
		return nil, fmt.Errorf("read the chunk index: %w", err)
	}
	var idx machine.StateIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("read the chunk index: %w", err)
	}
	chunks := make([]Chunk, 0, len(idx.Chunks))
	for _, c := range idx.Chunks {
		chunks = append(chunks, Chunk{Offset: c.Offset, Size: c.SizeBytes, SHA256: c.SHA256, Path: filepath.Join(dir, c.SHA256)})
	}
	return NewMemory(idx.SizeBytes, chunks)
}

// Size is the length of the memory file.
func (m *Memory) Size() int64 { return m.size }

// Close closes the chunks' files.
func (m *Memory) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for i, f := range m.open {
		if f != nil {
			errs = append(errs, f.Close())
			m.open[i] = nil
		}
	}
	return errors.Join(errs...)
}

// Page fills p with the bytes of the file at off. It reports zero when no chunk
// covers any of them, so the caller can map the kernel's zero page instead of
// copying.
func (m *Memory) Page(off int64, p []byte) (zero bool, err error) {
	if off < 0 || off > m.size-int64(len(p)) {
		return false, fmt.Errorf("%d bytes at %d are outside the memory file's %d", len(p), off, m.size)
	}
	clear(p)
	zero = true
	end := off + int64(len(p))
	i, _ := slices.BinarySearchFunc(m.chunks, off, func(c Chunk, at int64) int {
		switch {
		case c.Offset+c.Size <= at:
			return -1
		case c.Offset > at:
			return 1
		}
		return 0
	})
	for ; i < len(m.chunks) && m.chunks[i].Offset < end; i++ {
		c := m.chunks[i]
		f, err := m.checked(i)
		if err != nil {
			return false, err
		}
		from, to := max(off, c.Offset), min(end, c.Offset+c.Size)
		if _, err := f.ReadAt(p[from-off:to-off], from-c.Offset); err != nil {
			return false, fmt.Errorf("read chunk %s at %d: %w", c.SHA256, from-c.Offset, err)
		}
		zero = false
	}
	return zero, nil
}

// checked returns chunk i's file, opening it and comparing its digest the
// first time.
func (m *Memory) checked(i int) (*os.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f := m.open[i]; f != nil {
		return f, nil
	}
	c := m.chunks[i]
	f, err := os.Open(c.Path)
	if err != nil {
		return nil, fmt.Errorf("open chunk %s: %w", c.SHA256, err)
	}
	h := sha256.New()
	// One byte past the size is read, so a file longer than its chunk fails
	// the length check.
	n, err := io.Copy(h, io.NewSectionReader(f, 0, c.Size+1))
	switch {
	case err != nil:
		err = fmt.Errorf("read chunk %s: %w", c.SHA256, err)
	case n != c.Size || hex.EncodeToString(h.Sum(nil)) != c.SHA256:
		err = fmt.Errorf("chunk %s does not match its digest", c.SHA256)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	m.open[i] = f
	return f, nil
}

// errNoRegion is a fault at an address no region maps.
var errNoRegion = errors.New("no guest region maps the address")

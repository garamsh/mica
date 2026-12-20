// Package pullrecord keeps, in one file, how each image on the node was
// pulled: anonymously or with the node's own credentials, or with which of a
// pull's credentials, by their hashes (image.Provenance). A hash is a SHA-256
// of the credential, so a weak password can be guessed from it offline: the
// file is mode 0600 and no credential is in it.
package pullrecord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// FileName is the record's name in the state directory. It is not under the
// image store's directory, whose sweep removes what it does not know.
const FileName = "image-pulls.json"

type entry struct {
	Public bool     `json:"public,omitempty"`
	Hashes []string `json:"hashes,omitempty"`
}

// Store is an image.Provenance in a file.
type Store struct {
	path string
	mu   sync.Mutex
	m    map[machine.ImageDigest]entry
}

var _ image.Provenance = (*Store)(nil)

// New opens the record in the directory, which holds none yet if the file is
// absent. A file that cannot be read as a record fails: starting with an empty
// one would take the checks away from images pulled with credentials.
func New(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, FileName), m: make(map[machine.ImageDigest]entry)}
	raw, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("read the image pull record: %w", err)
	}
	if err := json.Unmarshal(raw, &s.m); err != nil {
		return nil, fmt.Errorf("read the image pull record %s: %w", s.path, err)
	}
	return s, nil
}

// Get implements image.Provenance. An image with no entry is Public.
func (s *Store) Get(_ context.Context, d machine.ImageDigest) (image.Pulled, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[d]
	if !ok {
		return image.Pulled{Public: true}, nil
	}
	return image.Pulled{Public: e.Public, Hashes: slices.Clone(e.Hashes)}, nil
}

// Put implements image.Provenance. The file is replaced whole, by a rename of
// a synced temporary file, so a crash leaves the old record or the new one.
func (s *Store) Put(_ context.Context, d machine.ImageDigest, p image.Pulled) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[machine.ImageDigest]entry, len(s.m)+1)
	for k, v := range s.m {
		next[k] = v
	}
	next[d] = entry{Public: p.Public, Hashes: slices.Clone(p.Hashes)}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), FileName+".*")
	if err != nil {
		return fmt.Errorf("write the image pull record: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(raw)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("write the image pull record: %w", werr)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("write the image pull record: %w", err)
	}
	s.m = next
	return nil
}

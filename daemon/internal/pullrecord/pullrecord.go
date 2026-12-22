// Package pullrecord keeps, in one file, how each image on the node was
// pulled: anonymously or with the node's own credentials, or with which of a
// pull's credentials, by their hashes (image.Provenance). A hash is keyed with
// HMAC-SHA-256 under a random key of the node's, kept in a file beside the
// record, both mode 0600: no credential is in either, and a record that leaks
// without the key cannot be checked against guessed passwords.
package pullrecord

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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

// KeyFileName is the key's name beside it.
const KeyFileName = "image-pulls.key"

type entry struct {
	Public bool     `json:"public,omitempty"`
	Hashes []string `json:"hashes,omitempty"`
}

// Store is an image.Provenance in a file.
type Store struct {
	path string
	key  []byte
	mu   sync.Mutex
	m    map[machine.ImageDigest]entry
}

var _ image.Provenance = (*Store)(nil)

// New opens the record in the directory, which holds none yet if the file is
// absent. A file that cannot be read as a record fails: starting with an empty
// one would take the checks away from images pulled with credentials.
func New(dir string) (*Store, error) {
	key, err := loadKey(filepath.Join(dir, KeyFileName))
	if err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, FileName), key: key, m: make(map[machine.ImageDigest]entry)}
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

// loadKey reads the key, making it when there is none. A key of another size
// is refused rather than replaced: a new key would make every record unmatched.
func loadKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("make the image pull record's key: %w", err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, fmt.Errorf("write the image pull record's key: %w", err)
		}
		_, werr := f.Write(key)
		if werr == nil {
			werr = f.Sync()
		}
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return nil, fmt.Errorf("write the image pull record's key: %w", werr)
		}
		return key, syncDir(filepath.Dir(path))
	}
	if err != nil {
		return nil, fmt.Errorf("read the image pull record's key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("the image pull record's key %s is %d bytes, not 32", path, len(key))
	}
	return key, nil
}

// syncDir makes a rename or a new file in the directory durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	if cerr := d.Close(); serr == nil {
		serr = cerr
	}
	return serr
}

// Key implements image.Provenance.
func (s *Store) Key(hash string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(hash))
	return hex.EncodeToString(m.Sum(nil))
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
	maps.Copy(next, s.m)
	next[d] = entry{Public: p.Public, Hashes: slices.Clone(p.Hashes)}
	return s.replace(next)
}

// Forget implements image.Provenance. The file is left as it is when no image
// is gone.
func (s *Store) Forget(_ context.Context, gone func(machine.ImageDigest) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.m)
	maps.DeleteFunc(next, func(d machine.ImageDigest, _ entry) bool { return gone(d) })
	if len(next) == len(s.m) {
		return nil
	}
	return s.replace(next)
}

// replace writes next as the record. The caller holds mu.
func (s *Store) replace(next map[machine.ImageDigest]entry) error {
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
	if err := syncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("write the image pull record: %w", err)
	}
	s.m = next
	return nil
}

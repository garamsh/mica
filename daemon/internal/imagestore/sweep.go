package imagestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/garamsh/mica/daemon/internal/image"
)

// LentOutputs implements image.Store. An output is lent when another user than
// the daemon's owns it. An area without one, which a pull cut short at its first
// step leaves, is skipped.
func (s *Store) LentOutputs(ctx context.Context) ([]image.LentOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	staged, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return nil, err
	}
	var out []image.LentOutput
	for _, e := range staged {
		dir, err := s.stagePath(e.Name())
		if err != nil {
			continue // A temporary file of the store's, no staging area.
		}
		output := filepath.Join(dir, "output")
		uid, err := ownerOf(output)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, err
		case int(uid) != os.Geteuid():
			out = append(out, image.LentOutput{Staging: image.Staging{ID: e.Name(), Output: output}, UID: uid})
		}
	}
	return out, nil
}

// Sweep implements image.Store. It removes every staging area but those to keep,
// the temporary file of an interrupted index swap, and every blob no listed manifest
// reaches. It fails without removing a blob when a listed manifest cannot be
// read, since what that image reaches is then unknown.
func (s *Store) Sweep(ctx context.Context, keep ...image.Staging) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	idx, err := s.readIndex()
	if err != nil {
		return err
	}
	reached, err := s.reached(idx)
	if err != nil {
		return err
	}

	staged, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range staged {
		if slices.ContainsFunc(keep, func(k image.Staging) bool { return k.ID == e.Name() }) {
			continue
		}
		errs = append(errs, os.RemoveAll(filepath.Join(s.stagingDir(), e.Name())))
	}
	errs = append(errs, os.Remove(s.indexPath()+".tmp"))
	blobs, err := os.ReadDir(s.blobsDir())
	if err != nil {
		return err
	}
	for _, e := range blobs {
		if !reached[e.Name()] {
			errs = append(errs, os.RemoveAll(filepath.Join(s.blobsDir(), e.Name())))
		}
	}
	errs = append(errs, syncDir(s.blobsDir()))

	s.mu.Lock()
	clear(s.stages)
	s.mu.Unlock()
	return errors.Join(withoutNotExist(errs)...)
}

func withoutNotExist(errs []error) []error {
	var kept []error
	for _, err := range errs {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			kept = append(kept, err)
		}
	}
	return kept
}

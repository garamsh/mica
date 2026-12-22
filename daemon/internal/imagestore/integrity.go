package imagestore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Integrity is how the Image Store keeps an image's file from changing after
// it is sealed (ADR 0008, ADR 0171).
type Integrity string

const (
	// FSVerity has the host kernel check every read with fs-verity. It is
	// the default.
	FSVerity Integrity = "fs-verity"
	// DigestAtPull is the operator's choice on a node whose kernel has no
	// fs-verity: the SHA-256 taken at Seal, and a check of the file's mode,
	// owner, size and modification time before a boot. It checks no read, so
	// a block changed on disk after the check reaches the guest, and root can
	// restore a modification time (ADR 0171 item 4).
	DigestAtPull Integrity = "digest-at-pull"
)

// Valid reports whether i is one of the two modes.
func (i Integrity) Valid() bool { return i == FSVerity || i == DigestAtPull }

// Option sets what New takes besides the directory and the clock.
type Option func(*Store)

// WithIntegrity selects the mode. Without it the Store is in FSVerity.
func WithIntegrity(i Integrity) Option { return func(s *Store) { s.mode = i } }

// WithRehashOnBoot makes Locate in DigestAtPull measure the whole file again
// before it answers, at the cost of reading it. It has no effect in FSVerity.
func WithRehashOnBoot(on bool) Option { return func(s *Store) { s.rehash = on } }

// modeOf is the mode an image was pulled under: the one its layer records, or
// FSVerity for an image sealed before the mode was recorded.
func modeOf(layer descriptor) Integrity {
	if m := layer.Annotations[integrityAnnotation]; m != "" {
		return Integrity(m)
	}
	return FSVerity
}

// requireImagesDirs fails when a directory of the layout is not the daemon's
// or can be written by another user, which digest-at-pull relies on in place
// of the kernel (ADR 0171 item 3).
func (s *Store) requireImagesDirs() error {
	for _, d := range []string{s.dir, filepath.Dir(s.blobsDir()), s.blobsDir()} {
		info, err := os.Stat(d)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("the owner of %s cannot be read", d)
		}
		if int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("%s is owned by user %d, not by micad's user %d", d, st.Uid, os.Geteuid())
		}
		if perm := info.Mode().Perm(); perm&0o022 != 0 {
			return fmt.Errorf("%s has the mode %04o, which lets a user other than micad's write it; remove the group and other write bits", d, perm)
		}
	}
	return nil
}

// checkDigestAtPull checks the file of an image pulled under DigestAtPull
// against what Seal recorded, without following a link.
func (s *Store) checkDigestAtPull(path string, layer descriptor, hexSum string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.Mode().IsRegular():
		return errors.New("is not a regular file")
	case info.Mode().Perm() != imageMode || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0:
		return fmt.Errorf("has the mode %v, not %04o", info.Mode(), imageMode)
	case !ok:
		return errors.New("its owner cannot be read")
	case int(st.Uid) != os.Geteuid():
		return fmt.Errorf("is owned by user %d, not by micad's user %d", st.Uid, os.Geteuid())
	case info.Size() != layer.Size:
		return fmt.Errorf("has the size %d, recorded as %d", info.Size(), layer.Size)
	}
	want, err := time.Parse(time.RFC3339Nano, layer.Annotations[mtimeAnnotation])
	if err != nil {
		return fmt.Errorf("has no readable modification time recorded: %w", err)
	}
	if got := info.ModTime(); !got.Equal(want) {
		return fmt.Errorf("has the modification time %s, recorded as %s", got.UTC().Format(time.RFC3339Nano), want.UTC().Format(time.RFC3339Nano))
	}
	if !s.rehash {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hexSum {
		return fmt.Errorf("has the SHA-256 %s, recorded as %s", got, hexSum)
	}
	return nil
}

// adoptBlobTime returns the modification time Seal records for the output
// whose SHA-256 is hexSum. Publish keeps a blob already in the layout in place
// of the output, so when one is there the output takes its time, and the
// record then holds whichever of the two files ends up under the name.
func (s *Store) adoptBlobTime(output, hexSum string) (time.Time, error) {
	existing, err := os.Lstat(s.blobPath(hexSum))
	switch {
	case err == nil:
		t := existing.ModTime()
		return t, os.Chtimes(output, t, t)
	case !errors.Is(err, os.ErrNotExist):
		return time.Time{}, err
	}
	info, err := os.Stat(output)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

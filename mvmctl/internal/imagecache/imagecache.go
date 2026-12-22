// Package imagecache puts mvmd's image cache on a file system of its own with fs-verity, an ext4
// with the verity feature in a file of the state directory, on a host whose own file system takes
// no fs-verity, such as a desktop's ext4 (ADR 0087 item 1). The mvmd package's mount unit mounts
// the file at the image cache; this package makes the file and starts the unit.
package imagecache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/system"
)

const (
	// File is the ext4 the mount unit mounts, beside the image cache in the packages' state
	// directory.
	File = hostcheck.DefaultStateDir + "/images.ext4"
	// Unit is the mvmd package's mount unit, which mounts File at the image cache when File
	// exists.
	Unit = "var-lib-mvmd-images.mount"
	// Label is the ext4's label.
	Label = "mvmd-images"
	// MinBytes is the least size of the file system: the configuration template's conversion
	// output, output_bytes, which a pull stages in the cache, is 8 GiB.
	MinBytes = 8 << 30
)

// Host is the host whose image cache is put on the file system.
type Host struct {
	// Root is the host's file tree, / on a real host; File and the image cache are under it.
	Root string
	// Kernel answers which file system a directory is on and whether it takes fs-verity.
	Kernel hostcheck.Kernel
	// Commands runs mkfs.ext4 and systemctl.
	Commands system.Commands
}

// Ensure leaves the image cache on a file system that takes fs-verity, and says what it did: it
// does nothing where the cache's file system takes fs-verity already, starts the mount unit where
// File exists, and otherwise makes File as a sparse ext4 of size bytes with the verity feature
// and starts the unit. A run again after any of them does nothing more, so it is safe to repeat.
// It refuses to mount over an image cache directory that holds entries, which the mount would
// hide.
func (h Host) Ensure(ctx context.Context, size int64) (string, error) {
	dir := filepath.Join(h.Root, hostcheck.ImageCache(hostcheck.DefaultStateDir))
	file := filepath.Join(h.Root, File)
	if ok, err := h.takesVerity(dir); err != nil {
		return "", err
	} else if ok {
		return fmt.Sprintf("the file system of %s takes fs-verity: no file system is made", dir), nil
	}
	made := false
	switch _, err := os.Lstat(file); {
	case errors.Is(err, fs.ErrNotExist):
		if err := h.make(ctx, dir, file, size); err != nil {
			return "", err
		}
		made = true
	case err != nil:
		return "", err
	}
	if _, err := h.Commands.Run(ctx, "systemctl", "start", Unit); err != nil {
		return "", fmt.Errorf("mount %s at %s: %w", file, dir, err)
	}
	// The mounted file system's root is the cache's directory, which mvmd keeps at 0700.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	if ok, err := h.takesVerity(dir); err != nil {
		return "", err
	} else if !ok {
		return "", fmt.Errorf("%s is mounted at %s and takes no fs-verity: boot a kernel built with CONFIG_FS_VERITY", file, dir)
	}
	if made {
		return fmt.Sprintf("made %s, a sparse ext4 of %d GiB with the verity feature, and mounted it at %s with %s", file, size>>30, dir, Unit), nil
	}
	return fmt.Sprintf("mounted %s at %s with %s", file, dir, Unit), nil
}

// takesVerity reports whether the file system of dir, or of its nearest ancestor that exists,
// takes fs-verity, trying it on the file systems that have it.
func (h Host) takesVerity(dir string) (bool, error) {
	f, err := h.Kernel.FileSystem(dir)
	if err != nil {
		return false, err
	}
	switch f.Type {
	case "ext4", "f2fs", "btrfs":
		return h.Kernel.VerityEnables(f.Dir)
	default:
		return false, nil
	}
}

// make writes file as a sparse ext4 of size bytes with the verity feature, and the empty directory
// it is mounted at. A file mkfs.ext4 failed on is removed.
func (h Host) make(ctx context.Context, dir, file string, size int64) error {
	if size < MinBytes {
		return fmt.Errorf("the image cache's file system must hold at least %d GiB, the conversion output a pull stages in it; %d GiB was asked for", MinBytes>>30, size>>30)
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s holds %d entries, which a file system mounted over it would hide: move them out of it, then run this again", dir, len(entries))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
		return errors.Join(err, os.Remove(file))
	}
	if _, err := h.Commands.Run(ctx, "mkfs.ext4", "-q", "-F", "-O", "verity", "-m", "0", "-L", Label, file); err != nil {
		return errors.Join(fmt.Errorf("make the image cache's file system: %w", err), os.Remove(file))
	}
	return nil
}

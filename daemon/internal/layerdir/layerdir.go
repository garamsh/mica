// Package layerdir is the adapter behind machine.Layers: the node's layer
// directory, where a plugin layer is the file named by the hex of its digest
// (ADR 0180 item 1).
package layerdir

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The EROFS superblock starts 1024 bytes into the file; its magic is its first
// four bytes, little-endian, and its filesystem UUID the 16 bytes at 48
// (linux/fs/erofs/erofs_fs.h).
const (
	superblockOffset = 1024
	erofsMagic       = 0xE0F5E1E2
	uuidOffset       = 48
	superblockRead   = uuidOffset + 16
)

var digestForm = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)

// Directory is the node's layer directory.
type Directory struct {
	dir string

	mu sync.Mutex
	// checked are the layers whose content was hashed, by path, with the
	// identity of the file they were hashed from.
	checked map[string]checkedLayer
}

type checkedLayer struct {
	identity identity
	layer    machine.Layer
}

// identity is what tells one file's content from another's without reading
// it: a layer is hashed again only when one of these differs (ADR 0180 item 1).
type identity struct {
	dev, ino     uint64
	size         int64
	mtime, ctime syscall.Timespec
}

var _ machine.Layers = (*Directory)(nil)

// New returns the layer directory at dir, which must be an absolute path. It
// may not exist yet, since the client that fills it can start after micad; a
// path that exists and is not a directory is refused.
func New(dir string) (*Directory, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the layer directory %q is not an absolute path", dir)
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("the layer directory: %w", err)
	case !info.IsDir():
		return nil, fmt.Errorf("the layer directory %q is not a directory", dir)
	}
	return &Directory{dir: filepath.Clean(dir), checked: make(map[string]checkedLayer)}, nil
}

// Open implements machine.Layers.
func (d *Directory) Open(ctx context.Context, digest string) (machine.LayerFile, error) {
	m := digestForm.FindStringSubmatch(digest)
	if m == nil {
		return machine.LayerFile{}, fmt.Errorf("%q is not a sha256 digest", digest)
	}
	path := filepath.Join(d.dir, m[1])
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return machine.LayerFile{}, fmt.Errorf("%w: %s", machine.ErrLayerAbsent, digest)
	case errors.Is(err, syscall.ELOOP):
		return machine.LayerFile{}, fmt.Errorf("%w: layer %s is a symbolic link", machine.ErrLayerInvalid, path)
	case err != nil:
		return machine.LayerFile{}, fmt.Errorf("open layer %s: %w", path, err)
	}
	defer f.Close()
	id, err := check(f, path)
	if err != nil {
		return machine.LayerFile{}, err
	}
	d.mu.Lock()
	c, ok := d.checked[path]
	d.mu.Unlock()
	if ok && c.identity == id && c.layer.Digest == digest {
		return machine.LayerFile{Layer: c.layer, Path: path}, nil
	}
	uuid, err := superblockUUID(f, path)
	if err != nil {
		return machine.LayerFile{}, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, readerAt(ctx, f)); err != nil {
		return machine.LayerFile{}, fmt.Errorf("hash layer %s: %w", path, err)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		return machine.LayerFile{}, fmt.Errorf("%w: layer %s hashes to %s, not the digest it is named by", machine.ErrLayerInvalid, path, got)
	}
	layer := machine.Layer{Digest: digest, SizeBytes: uint64(id.size), UUID: uuid}
	d.mu.Lock()
	d.checked[path] = checkedLayer{identity: id, layer: layer}
	d.mu.Unlock()
	return machine.LayerFile{Layer: layer, Path: path}, nil
}

// check refuses a file that is not regular, not readable by all or writable by
// its group or others, and returns its identity.
func check(f *os.File, path string) (identity, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return identity{}, fmt.Errorf("stat layer %s: %w", path, err)
	}
	mode := st.Mode
	switch {
	case mode&syscall.S_IFMT != syscall.S_IFREG:
		return identity{}, fmt.Errorf("%w: layer %s is not a regular file", machine.ErrLayerInvalid, path)
	case mode&0o444 != 0o444:
		return identity{}, fmt.Errorf("%w: layer %s is not readable by all (mode %#o), which every VMM's user needs", machine.ErrLayerInvalid, path, mode&0o777)
	case mode&0o022 != 0:
		return identity{}, fmt.Errorf("%w: layer %s is writable by its group or others (mode %#o)", machine.ErrLayerInvalid, path, mode&0o777)
	}
	return identity{dev: uint64(st.Dev), ino: st.Ino, size: st.Size, mtime: st.Mtim, ctime: st.Ctim}, nil
}

// superblockUUID reads the EROFS superblock and returns its filesystem UUID in
// the 8-4-4-4-12 form; a file with no EROFS magic is refused.
func superblockUUID(f *os.File, path string) (string, error) {
	sb := make([]byte, superblockRead)
	if _, err := f.ReadAt(sb, superblockOffset); err != nil {
		return "", fmt.Errorf("%w: layer %s is not an EROFS: read its superblock: %v", machine.ErrLayerInvalid, path, err)
	}
	if binary.LittleEndian.Uint32(sb) != erofsMagic {
		return "", fmt.Errorf("%w: layer %s is not an EROFS: its superblock has no EROFS magic", machine.ErrLayerInvalid, path)
	}
	u := sb[uuidOffset:]
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16]), nil
}

// readerAt reads the file from its start, stopping once ctx ends.
func readerAt(ctx context.Context, f *os.File) io.Reader {
	return &ctxReader{ctx: ctx, r: io.NewSectionReader(f, 0, 1<<62)}
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

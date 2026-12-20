package layerdir_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/layerdir"
	"github.com/garamsh/mvmd/daemon/internal/machine"
)

const uuid = "0b8f6a4e-3c1d-4f2a-9e7b-5d6c8a1f2e3d"

// erofs is 8 KiB whose EROFS superblock carries the magic and uuid's bytes, and the fill byte.
func erofs(fill byte) []byte {
	b := make([]byte, 8192)
	b[4096] = fill
	binary.LittleEndian.PutUint32(b[1024:], 0xE0F5E1E2)
	raw, _ := hex.DecodeString("0b8f6a4e3c1d4f2a9e7b5d6c8a1f2e3d")
	copy(b[1024+48:], raw)
	return b
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// put writes content into dir under the hex of digest, with mode.
func put(t *testing.T, dir, digest string, content []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, digest[len("sha256:"):])
	require.NoError(t, os.WriteFile(path, content, 0o600))
	require.NoError(t, os.Chmod(path, mode))
	return path
}

func open(t *testing.T) (*layerdir.Directory, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := layerdir.New(dir)
	require.NoError(t, err)
	return d, dir
}

// A layer is found by its digest with its size and the filesystem UUID of its superblock.
func TestOpen_ReturnsTheLayerOfTheDigest(t *testing.T) {
	d, dir := open(t)
	content := erofs(1)
	path := put(t, dir, digestOf(content), content, 0o644)
	got, err := d.Open(context.Background(), digestOf(content))
	require.NoError(t, err)
	assert.Equal(t, machine.LayerFile{Layer: machine.Layer{Digest: digestOf(content), SizeBytes: 8192, UUID: uuid}, Path: path}, got)
}

// A file that fails a check is ErrLayerInvalid, and a digest of no file ErrLayerAbsent.
func TestOpen_RefusesAFileThatFailsItsChecks(t *testing.T) {
	ctx := context.Background()
	good := erofs(1)
	notErofs := make([]byte, 8192)
	for name, tc := range map[string]struct {
		content []byte
		named   string
		mode    os.FileMode
	}{
		"content of another digest": {good, digestOf(erofs(2)), 0o644},
		"writable by its group":     {good, digestOf(good), 0o664},
		"not readable by others":    {good, digestOf(good), 0o640},
		"no EROFS magic":            {notErofs, digestOf(notErofs), 0o644},
		"shorter than a superblock": {[]byte("x"), digestOf([]byte("x")), 0o644},
	} {
		t.Run(name, func(t *testing.T) {
			d, dir := open(t)
			put(t, dir, tc.named, tc.content, tc.mode)
			_, err := d.Open(ctx, tc.named)
			assert.ErrorIs(t, err, machine.ErrLayerInvalid)
		})
	}
	t.Run("a symbolic link", func(t *testing.T) {
		d, dir := open(t)
		target := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.WriteFile(target, good, 0o644))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, digestOf(good)[len("sha256:"):])))
		_, err := d.Open(ctx, digestOf(good))
		assert.ErrorIs(t, err, machine.ErrLayerInvalid)
	})
	t.Run("absent", func(t *testing.T) {
		d, _ := open(t)
		_, err := d.Open(ctx, digestOf(good))
		assert.ErrorIs(t, err, machine.ErrLayerAbsent)
	})
}

// A file whose content changed after its first check is hashed again and refused, even at the
// same size.
func TestOpen_HashesAgainAFileThatChanged(t *testing.T) {
	ctx := context.Background()
	d, dir := open(t)
	content := erofs(1)
	path := put(t, dir, digestOf(content), content, 0o644)
	_, err := d.Open(ctx, digestOf(content))
	require.NoError(t, err)

	require.NoError(t, os.Chmod(path, 0o600))
	require.NoError(t, os.WriteFile(path, erofs(2), 0o600))
	require.NoError(t, os.Chmod(path, 0o644))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
	_, err = d.Open(ctx, digestOf(content))
	assert.ErrorIs(t, err, machine.ErrLayerInvalid)
}

// A layer directory that does not exist yet is accepted and holds no layer; a path that is a
// file is refused.
func TestNew_AcceptsADirectoryNotMadeYet(t *testing.T) {
	d, err := layerdir.New(filepath.Join(t.TempDir(), "later"))
	require.NoError(t, err)
	_, err = d.Open(context.Background(), digestOf(erofs(1)))
	assert.ErrorIs(t, err, machine.ErrLayerAbsent)

	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	_, err = layerdir.New(file)
	assert.Error(t, err, "the control: a file is not a layer directory")
}

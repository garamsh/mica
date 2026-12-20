package pullrecord

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/image"
)

func TestStoreKeepsWhatItWasGivenAcrossOpens(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := New(dir)
	require.NoError(t, err)

	got, err := s.Get(ctx, "sha256:a")
	require.NoError(t, err)
	assert.True(t, got.Public, "an image with no entry is public")

	require.NoError(t, s.Put(ctx, "sha256:a", image.Pulled{Hashes: []string{"h1", "h2"}}))
	require.NoError(t, s.Put(ctx, "sha256:b", image.Pulled{Public: true}))

	again, err := New(dir)
	require.NoError(t, err)
	got, err = again.Get(ctx, "sha256:a")
	require.NoError(t, err)
	assert.Equal(t, image.Pulled{Hashes: []string{"h1", "h2"}}, got)
	got, err = again.Get(ctx, "sha256:b")
	require.NoError(t, err)
	assert.True(t, got.Public)

	info, err := os.Stat(filepath.Join(dir, FileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestStoreRefusesAFileItCannotRead(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte("{"), 0o600))
	_, err := New(dir)
	assert.Error(t, err)
}

package pullrecord

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/machine"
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

// The record holds the keyed hash of what a pull brought and no byte of the credential, nor the
// unkeyed hash a leaked record could be guessed against, and another node's key keys it otherwise.
func TestStoreHoldsNoCredentialAndKeysItsHashes(t *testing.T) {
	const password, token = "pw-8f31-secret", "tok-52ab-secret"
	dir := t.TempDir()
	ctx := context.Background()
	s, err := New(dir)
	require.NoError(t, err)
	creds := image.RegistryCredentials{"registry.example": {Username: "org", Password: password, IdentityToken: token}}
	hash := creds.HashFor("registry.example/org/app")
	require.NotEmpty(t, hash)
	keyed := s.Key(hash)
	require.NoError(t, s.Put(ctx, "sha256:a", image.Pulled{Hashes: []string{keyed}}))

	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	require.NoError(t, err)
	assert.Contains(t, string(raw), keyed, "control: the record holds the keyed hash")
	for _, secret := range []string{password, token, "org", hash} {
		assert.NotContains(t, string(raw), secret)
	}
	assert.NotEqual(t, hash, keyed)

	again, err := New(dir)
	require.NoError(t, err)
	assert.Equal(t, keyed, again.Key(hash), "the key is kept across opens")
	other, err := New(t.TempDir())
	require.NoError(t, err)
	assert.NotEqual(t, keyed, other.Key(hash), "another node's key keys it otherwise")

	info, err := os.Stat(filepath.Join(dir, KeyFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestStoreForgetsTheGoneImagesAcrossOpens(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := New(dir)
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "sha256:gone", image.Pulled{Hashes: []string{"h1"}}))
	require.NoError(t, s.Put(ctx, "sha256:held", image.Pulled{Hashes: []string{"h2"}}))

	require.NoError(t, s.Forget(ctx, func(d machine.ImageDigest) bool { return d == "sha256:gone" }))

	again, err := New(dir)
	require.NoError(t, err)
	got, err := again.Get(ctx, "sha256:gone")
	require.NoError(t, err)
	assert.Equal(t, image.Pulled{Public: true}, got, "an image with no entry is public")
	got, err = again.Get(ctx, "sha256:held")
	require.NoError(t, err)
	assert.Equal(t, image.Pulled{Hashes: []string{"h2"}}, got)
}

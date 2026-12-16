package keys_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/egress/internal/keys"
	"github.com/garamsh/mvmd/lib/sealed"
)

// newKey returns an X25519 key and its PKCS #8 PEM, as openssl genpkey -algorithm X25519 writes it.
func newKey(t *testing.T) (*ecdh.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func write(t *testing.T, path string, b []byte, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, b, mode))
	require.NoError(t, os.Chmod(path, mode))
}

func id(k *ecdh.PrivateKey) string { return sealed.KeyID(k.PublicKey().Bytes()) }

func TestLoad_ReadsEachKeyFileByItsID(t *testing.T) {
	dir := t.TempDir()
	a, pa := newKey(t)
	b, pb := newKey(t)
	write(t, filepath.Join(dir, "a.pem"), pa, 0o600)
	write(t, filepath.Join(dir, "b.pem"), pb, 0o400)
	write(t, filepath.Join(dir, ".hidden"), []byte("not a key"), 0o600)

	got, errs := keys.Load(dir)
	assert.Empty(t, errs, "a dotfile is skipped")
	require.Len(t, got, 2)
	assert.True(t, got[id(a)].Equal(a))
	assert.True(t, got[id(b)].Equal(b))
	ids := []string{id(a), id(b)}
	if ids[0] > ids[1] {
		ids[0], ids[1] = ids[1], ids[0]
	}
	assert.Equal(t, ids, keys.IDs(got))
}

func TestLoad_HoldsNoKeyWithoutADirectory(t *testing.T) {
	got, errs := keys.Load("")
	assert.Empty(t, got)
	assert.Empty(t, errs)

	got, errs = keys.Load(filepath.Join(t.TempDir(), "absent"))
	assert.Empty(t, got)
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "read the key directory")
}

// Each file that is not a key only the gateway's user may read is refused by an error naming its
// path, never its content, and the other files' keys are still read.
func TestLoad_RefusesAFileThatIsNotAKeyOnlyTheGatewaysUserMayRead(t *testing.T) {
	_, valid := newKey(t)
	secretish := "-----BEGIN PRIVATE KEY-----\nbm90LWEta2V5LWJ1dC1zZWNyZXQ=\n-----END PRIVATE KEY-----\n"
	tests := []struct {
		name   string
		make   func(t *testing.T, path string)
		reason string
	}{
		{"a key a group may read", func(t *testing.T, p string) { write(t, p, valid, 0o640) }, "until it is 0600"},
		{"a key others may read", func(t *testing.T, p string) { write(t, p, valid, 0o604) }, "until it is 0600"},
		{"a key others may write", func(t *testing.T, p string) { write(t, p, valid, 0o602) }, "until it is 0600"},
		{"a link to a key", func(t *testing.T, p string) {
			target := filepath.Join(t.TempDir(), "target.pem")
			write(t, target, valid, 0o600)
			require.NoError(t, os.Symlink(target, p))
		}, "is a link"},
		{"a directory", func(t *testing.T, p string) { require.NoError(t, os.Mkdir(p, 0o700)) }, "not a regular file"},
		{"a fifo", func(t *testing.T, p string) { require.NoError(t, syscall.Mkfifo(p, 0o600)) }, "not a regular file"},
		{"a file of no PEM", func(t *testing.T, p string) { write(t, p, []byte("not-a-key-but-secret"), 0o600) }, "no PEM block"},
		{"a PEM that is no PKCS #8 key", func(t *testing.T, p string) { write(t, p, []byte(secretish), 0o600) }, "no PKCS #8"},
		{"a public key", func(t *testing.T, p string) {
			k, _ := newKey(t)
			der, err := x509.MarshalPKIXPublicKey(k.PublicKey())
			require.NoError(t, err)
			write(t, p, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600)
		}, "no PEM block of type PRIVATE KEY"},
		{"a file above the bound", func(t *testing.T, p string) { write(t, p, []byte(strings.Repeat("x", 64<<10+1)), 0o600) }, "above"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			good, pg := newKey(t)
			write(t, filepath.Join(dir, "good.pem"), pg, 0o600)
			path := filepath.Join(dir, "bad.pem")
			tt.make(t, path)

			got, errs := keys.Load(dir)
			require.Len(t, errs, 1)
			msg := errs[0].Error()
			assert.Contains(t, msg, path)
			assert.Contains(t, msg, tt.reason)
			for _, leak := range []string{"not-a-key-but-secret", "bm90LWEta2V5", "BEGIN"} {
				assert.NotContains(t, msg, leak)
			}
			assert.Equal(t, []string{id(good)}, keys.IDs(got), "the other file's key is still read")
		})
	}
}

func TestLoad_RefusesAKeyFileAnotherUserOwns(t *testing.T) {
	dir := t.TempDir()
	_, p := newKey(t)
	write(t, filepath.Join(dir, "k.pem"), p, 0o600)
	t.Cleanup(keys.SetEUID(os.Geteuid() + 1))

	got, errs := keys.Load(dir)
	assert.Empty(t, got)
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "not owned by the gateway's user")
	assert.False(t, errors.Is(errs[0], os.ErrNotExist))
}

func TestCreate_MakesAKeyLoadTakesOnlyWhenTheDirectoryHoldsNone(t *testing.T) {
	dir := t.TempDir()
	made, err := keys.Create(dir)
	require.NoError(t, err)
	require.NotEmpty(t, made)
	path := filepath.Join(dir, keys.CreatedKey)
	fi, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	held, refused := keys.Load(dir)
	assert.Empty(t, refused)
	assert.Equal(t, []string{made}, keys.IDs(held), "the key made is the one Load takes, by its ID")

	again, err := keys.Create(dir)
	require.NoError(t, err)
	assert.Empty(t, again, "a directory that holds a key gets none made")
	held, _ = keys.Load(dir)
	assert.Equal(t, []string{made}, keys.IDs(held), "and keeps the one it has")
}

func TestCreate_KeepsAFileItCannotTakeAndMakesNothingOverIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, keys.CreatedKey)
	_, b := newKey(t)
	write(t, path, b, 0o644) // Load refuses a key another user may read
	_, err := keys.Create(dir)
	require.Error(t, err)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, b, got, "the file is kept as it was")

	_, err = keys.Create("")
	assert.Error(t, err, "no directory, no key")
}

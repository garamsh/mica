package plugin_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

// tarOf is a tar of regular files, a name ending in / being a directory.
func tarOf(t *testing.T, files map[string]string) io.Reader {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		h := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}
		if name[len(name)-1] == '/' {
			h.Typeflag, h.Mode, h.Size = tar.TypeDir, 0o755, 0
		}
		require.NoError(t, tw.WriteHeader(h))
		_, err := tw.Write([]byte(files[name]))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &b
}

// names reads a tar's entry names and regular files' contents.
func names(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		b, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[h.Name] = string(b)
	}
}

func TestSplit_SeparatesUsrAndOptFromEtcAndAddsTheEnvironment(t *testing.T) {
	in := tarOf(t, map[string]string{"usr/": "", "usr/bin/": "", "usr/bin/node": "elf", "opt/": "", "opt/x": "x", "etc/": "", "etc/bash.bashrc": "rc"})
	kept := []string{"etc", "etc/bash.bashrc", "opt", "opt/x", "usr", "usr/bin", "usr/bin/node"}
	var usr, etc bytes.Buffer
	holds, err := plugin.Split(in, kept, map[string]string{"PATH": "/usr/local/share/nvm/current/bin:${PATH}"}, "mvmd-plugin-node.sh", &usr, &etc)
	require.NoError(t, err)
	assert.True(t, holds)
	assert.Equal(t, map[string]string{"usr/": "", "usr/bin/": "", "usr/bin/node": "elf", "opt/": "", "opt/x": "x"}, names(t, &usr))
	assert.Equal(t, map[string]string{
		"etc/": "", "etc/bash.bashrc": "rc", "etc/profile.d/": "",
		"etc/profile.d/mvmd-plugin-node.sh": "# The environment of a workspace plugin, from its Features' containerEnv.\nexport PATH=\"/usr/local/share/nvm/current/bin:${PATH}\"\n",
	}, names(t, &etc))
}

func TestSplit_WithNothingInEtcAndNoEnvironmentHasNoEtcLayer(t *testing.T) {
	var usr, etc bytes.Buffer
	holds, err := plugin.Split(tarOf(t, map[string]string{"usr/": ""}), []string{"usr"}, nil, "p.sh", &usr, &etc)
	require.NoError(t, err)
	assert.False(t, holds)
}

func TestSplit_RefusesAnEntryTheDiffDidNotKeep(t *testing.T) {
	var usr, etc bytes.Buffer
	_, err := plugin.Split(tarOf(t, map[string]string{"root/.bashrc": "x"}), []string{"usr"}, nil, "p.sh", &usr, &etc)
	require.ErrorContains(t, err, "root/.bashrc")
}

func TestLayerUUID_IsAVersion4UUIDOfTheTar(t *testing.T) {
	u := plugin.LayerUUID(sha256.Sum256([]byte("tar")))
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, u)
	assert.Equal(t, u, plugin.LayerUUID(sha256.Sum256([]byte("tar"))))
	assert.Equal(t, []string{"--quiet", "-T0", "--mkfs-time", "--tar=f", "--aufs", "--ovlfs-strip=1", "-U" + u, "out"}, plugin.MkfsArgs(u, "out"))
}

// TestMkfs builds an EROFS with the pinned mkfs.erofs the Makefile names in MKFS_EROFS, as the
// converter's tests do, and skips without it.
func TestMkfs(t *testing.T) {
	mkfs := os.Getenv("MKFS_EROFS")
	if _, err := os.Stat(mkfs); mkfs == "" || err != nil {
		t.Skip("MKFS_EROFS names no mkfs.erofs")
	}
	dir := t.TempDir()
	b, err := io.ReadAll(tarOf(t, map[string]string{"usr/": "", "usr/bin/": "", "usr/bin/node": "elf"}))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usr.tar"), b, 0o600))
	require.NoError(t, plugin.Mkfs(t.Context(), mkfs, filepath.Join(dir, "usr.tar"), filepath.Join(dir, "usr.erofs")))
	if fsck, err := exec.LookPath(filepath.Join(filepath.Dir(mkfs), "fsck.erofs")); err == nil {
		out, err := exec.CommandContext(t.Context(), fsck, filepath.Join(dir, "usr.erofs")).CombinedOutput()
		require.NoError(t, err, string(out))
	}
}

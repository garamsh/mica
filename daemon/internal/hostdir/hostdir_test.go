package hostdir_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/hostdir"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// layout makes root/share, root/sub/inner, a sibling outside the root, and the
// links an escape would use.
func layout(t *testing.T) (root, outside string, h *hostdir.Host) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{"root/share", "root/sub/inner", "outside", "state"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, d), 0o755))
	}
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape")))
	require.NoError(t, os.Symlink(filepath.Join(root, "share"), filepath.Join(root, "alias")))
	require.NoError(t, os.Symlink(filepath.Join(root, "sub"), filepath.Join(outside, "back")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), nil, 0o644))
	h, err := hostdir.New(root, "/usr/lib/virtiofsd", filepath.Join(base, "state"))
	require.NoError(t, err)
	return root, outside, h
}

func TestResolve_AllowsADirectoryBelowTheRootAndReportsItsOwner(t *testing.T) {
	root, _, h := layout(t)
	got, err := h.Resolve(context.Background(), filepath.Join(root, "share"))
	require.NoError(t, err)
	real, _ := filepath.EvalSymlinks(filepath.Join(root, "share"))
	assert.Equal(t, real, got.Path)
	assert.Equal(t, uint32(os.Getuid()), got.UID)
	assert.Equal(t, uint32(os.Getgid()), got.GID)
}

func TestResolve_FollowsALinkThatStaysInside(t *testing.T) {
	root, _, h := layout(t)
	got, err := h.Resolve(context.Background(), filepath.Join(root, "alias"))
	require.NoError(t, err)
	real, _ := filepath.EvalSymlinks(filepath.Join(root, "share"))
	assert.Equal(t, real, got.Path)
}

func TestResolve_Refusals(t *testing.T) {
	root, outside, h := layout(t)
	home, _ := os.UserHomeDir()
	for name, path := range map[string]string{
		"the root itself":          root,
		"a link out of the root":   filepath.Join(root, "escape"),
		"a sibling of the root":    outside,
		"slash":                    "/",
		"the home directory":       home,
		"dot dot out of the root":  filepath.Join(root, "share", "..", "..", "outside"),
		"a relative path":          "root/share",
		"a file":                   filepath.Join(root, "file"),
		"a path that is not there": filepath.Join(root, "nothing"),
		"an unclean path":          root + "//share",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.Resolve(context.Background(), path)
			require.Error(t, err)
			assert.ErrorIs(t, err, machine.ErrInvalid)
		})
	}
}

// A root that holds micad's own files refuses them and what holds them.
func TestResolve_RefusesMicadsOwnDirectories(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	require.NoError(t, os.MkdirAll(filepath.Join(state, "disks"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "other"), 0o755))
	h, err := hostdir.New(base, "/usr/lib/virtiofsd", state)
	require.NoError(t, err)
	for _, p := range []string{state, filepath.Join(state, "disks")} {
		_, err := h.Resolve(context.Background(), p)
		assert.ErrorIs(t, err, machine.ErrInvalid, p)
	}
	_, err = h.Resolve(context.Background(), filepath.Join(base, "other"))
	assert.NoError(t, err)

	// A directory that holds the state directory is refused too.
	h, err = hostdir.New(filepath.Dir(base), "/usr/lib/virtiofsd", state)
	require.NoError(t, err)
	_, err = h.Resolve(context.Background(), base)
	assert.ErrorIs(t, err, machine.ErrInvalid)
}

func TestNew_Refusals(t *testing.T) {
	_, err := hostdir.New("/", "/usr/lib/virtiofsd")
	assert.Error(t, err)
	_, err = hostdir.New("relative", "/usr/lib/virtiofsd")
	assert.Error(t, err)
	_, err = hostdir.New(t.TempDir(), "virtiofsd")
	assert.Error(t, err)
	_, err = hostdir.New(filepath.Join(t.TempDir(), "absent"), "/usr/lib/virtiofsd")
	assert.Error(t, err)
}

// A path that leaves the root and returns is judged by where it resolves to.
func TestResolve_JudgesTheResolvedPath(t *testing.T) {
	root, _, h := layout(t)
	got, err := h.Resolve(context.Background(), filepath.Join(root, "escape", "back"))
	require.NoError(t, err)
	real, _ := filepath.EvalSymlinks(filepath.Join(root, "sub"))
	assert.Equal(t, real, got.Path)
}

// A directory whose path from the root passes through a directory others can
// write is refused: they could replace it (ADR 0110 item 5).
func TestResolve_RefusesAPathThroughADirectoryOthersCanWrite(t *testing.T) {
	root, _, h := layout(t)
	for name, dir := range map[string]string{"the root": root, "a directory between": filepath.Join(root, "sub")} {
		for _, bit := range []os.FileMode{0o020, 0o002} {
			t.Run(name, func(t *testing.T) {
				info, err := os.Stat(dir)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(dir, info.Mode().Perm()|bit))
				t.Cleanup(func() { _ = os.Chmod(dir, info.Mode().Perm()) })
				_, err = h.Resolve(context.Background(), filepath.Join(root, "sub", "inner"))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "writable by its group or others")
			})
		}
	}
}

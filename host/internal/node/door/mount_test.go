package door

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// inMountNamespace runs the test again in a user and a mount namespace of its own, where it may mount
// and the machine sees nothing of it, and says whether this is that run.
func inMountNamespace(t *testing.T) bool {
	t.Helper()
	const inside = "MICA_DOOR_TEST_NAMESPACE"
	if os.Getenv(inside) != "" {
		return true
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), inside+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return false
}

// newMounter answers a mounter over two directories with the door c-1 and the volume gatewayVolume,
// as the kubelet has made it.
func newMounter(t *testing.T) bindMounter {
	t.Helper()
	dir := t.TempDir()
	b := bindMounter{pods: filepath.Join(dir, "pods"), doors: filepath.Join(dir, "doors")}
	require.NoError(t, os.MkdirAll(filepath.Join(b.pods, gatewayVolume.dir()), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(b.doors, "c-1"), 0o755))
	return b
}

func TestBindMounter_MountsADoorReadOnlyAndTakesItAway(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	b := newMounter(t)
	target := filepath.Join(b.pods, gatewayVolume.dir(), "mount")
	require.NoError(t, b.mount("c-1", gatewayVolume))

	// What the gateway makes in the door later is seen through the mount, which nobody writes by.
	require.NoError(t, os.WriteFile(filepath.Join(b.doors, "c-1", "later"), []byte("x"), 0o644))
	assert.FileExists(t, filepath.Join(target, "later"))
	assert.ErrorIs(t, os.WriteFile(filepath.Join(target, "mine"), nil, 0o644), unix.EROFS)
	var fsStat unix.Statfs_t
	require.NoError(t, unix.Statfs(target, &fsStat))
	assert.EqualValues(t, unix.ST_RDONLY|unix.ST_NOSUID|unix.ST_NODEV|unix.ST_NOEXEC,
		fsStat.Flags&(unix.ST_RDONLY|unix.ST_NOSUID|unix.ST_NODEV|unix.ST_NOEXEC))

	require.NoError(t, b.mount("c-1", gatewayVolume), "the kubelet may ask again")
	require.NoError(t, b.unmount(gatewayVolume))
	assert.NoDirExists(t, target, "one mount was there, not two")
	require.NoError(t, b.unmount(gatewayVolume))
}

func TestBindMounter_PutsADoorMadeAnewInTheOldOnesPlace(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	b := newMounter(t)
	target := filepath.Join(b.pods, gatewayVolume.dir(), "mount")
	require.NoError(t, b.mount("c-1", gatewayVolume))
	// The old directory is kept under another name, so its inode is not given to the new one.
	require.NoError(t, os.Rename(filepath.Join(b.doors, "c-1"), filepath.Join(b.doors, "old")))
	require.NoError(t, os.Mkdir(filepath.Join(b.doors, "c-1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(b.doors, "c-1", "new"), nil, 0o644))

	require.NoError(t, b.mount("c-1", gatewayVolume))
	assert.FileExists(t, filepath.Join(target, "new"))
	require.NoError(t, b.unmount(gatewayVolume))
	assert.NoDirExists(t, target)
}

// TestBindMounter_FollowsNoLink puts a link to a directory elsewhere in the place of each element of
// the two paths.
func TestBindMounter_FollowsNoLink(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	for _, c := range []struct {
		name string
		at   func(bindMounter) string
	}{
		{"the door", func(b bindMounter) string { return filepath.Join(b.doors, "c-1") }},
		{"the Pod's directory", func(b bindMounter) string { return filepath.Join(b.pods, testUID) }},
		{"the Pod's volumes", func(b bindMounter) string { return filepath.Join(b.pods, testUID, "volumes") }},
		{"the volume", func(b bindMounter) string { return filepath.Join(b.pods, gatewayVolume.dir()) }},
		{"the target", func(b bindMounter) string { return filepath.Join(b.pods, gatewayVolume.dir(), "mount") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newMounter(t)
			// The link leads to a tree of the same shape, so that following it would succeed.
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			at := c.at(b)
			if err := os.Rename(at, elsewhere); err != nil {
				require.ErrorIs(t, err, os.ErrNotExist)
				require.NoError(t, os.Mkdir(elsewhere, 0o755))
			}
			require.NoError(t, os.Symlink(elsewhere, at))
			before := mounts(t)

			assert.Error(t, b.mount("c-1", gatewayVolume))
			assert.Equal(t, before, mounts(t))
			if c.name != "the door" {
				assert.Error(t, b.unmount(gatewayVolume))
			}
			assert.DirExists(t, elsewhere)
			link, err := os.Readlink(at)
			require.NoError(t, err)
			assert.Equal(t, elsewhere, link)
		})
	}
}

func TestBindMounter_UnmountLeavesADirectoryThatIsNotEmpty(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	b := newMounter(t)
	file := filepath.Join(b.pods, gatewayVolume.dir(), "mount", "kept")
	require.NoError(t, os.Mkdir(filepath.Dir(file), 0o750))
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	assert.ErrorIs(t, b.unmount(gatewayVolume), unix.ENOTEMPTY)
	assert.FileExists(t, file)
}

func mounts(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)
	return string(b)
}

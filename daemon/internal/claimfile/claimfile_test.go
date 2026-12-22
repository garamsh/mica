package claimfile_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/claimfile"
	"github.com/garamsh/mica/daemon/internal/machine"
)

const capacity = 256 << 20

func newClaims(t *testing.T) *claimfile.Claims {
	t.Helper()
	mkfs, err := exec.LookPath("mkfs.ext4")
	require.NoError(t, err)
	return claimfile.New(mkfs, claimfile.WithoutMountCheck())
}

// taken takes the claim at dir and lets it go at the end of the test.
func taken(t *testing.T, c *claimfile.Claims, dir string, capacity uint64) machine.Claim {
	t.Helper()
	claim, err := c.Take(context.Background(), dir, capacity)
	require.NoError(t, err)
	t.Cleanup(func() { _ = claim.Close() })
	return claim
}

func image(dir string) string { return filepath.Join(dir, ".mica-volume", "disk.img") }

// fsck fails unless the ext4 at path is whole.
func fsck(t *testing.T, path string) {
	t.Helper()
	out, err := exec.Command("e2fsck", "-fn", path).CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestTake_MakesTheDiskOnceSparseAndWhole(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "lost+found"), 0o700))
	first := taken(t, c, dir, capacity)
	assert.Equal(t, image(dir), first.Image())
	fsck(t, first.Image())
	info, err := os.Stat(first.Image())
	require.NoError(t, err)
	assert.EqualValues(t, capacity-16<<20, info.Size(), "the claim's own filesystem keeps some room")
	assert.Less(t, info.Sys().(*syscall.Stat_t).Blocks*512, info.Size()/2, "the disk is sparse")
	require.NoError(t, first.Close())

	again := taken(t, c, dir, capacity)
	assert.Equal(t, first.Mark(), again.Mark(), "the disk is not made anew")
}

func TestTake_RefusesAClaimThatHoldsOtherFilesAndChangesNothing(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o644))
	_, err := c.Take(context.Background(), dir, capacity)
	require.ErrorIs(t, err, machine.ErrClaimRefused)
	assert.ErrorContains(t, err, "notes.txt")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// A repair of the claim's filesystem moves what lost its name to lost+found,
// which may be the disk.
func TestTake_RefusesAClaimWhoseRepairMayHaveMovedTheDisk(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	found := filepath.Join(dir, "lost+found", "#12")
	require.NoError(t, os.MkdirAll(found, 0o700))
	_, err := c.Take(context.Background(), dir, capacity)
	require.ErrorIs(t, err, machine.ErrClaimRefused)
	assert.ErrorContains(t, err, "lost+found")
	assert.NoDirExists(t, filepath.Join(dir, ".mica-volume"))

	require.NoError(t, os.Remove(found))
	taken(t, c, dir, capacity)
}

// The kubelet makes the directory of a subPath in the claim once a Pod used it.
func TestTake_LeavesOtherEntriesBesideItsDiskAlone(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	mark := taken(t, c, dir, capacity).Mark()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	_, err := c.Take(context.Background(), dir, capacity)
	require.ErrorIs(t, err, machine.ErrClaimHeld)
	assert.NotEmpty(t, mark.Disk)
	assert.DirExists(t, filepath.Join(dir, "sub"))
}

// A micad killed while it makes a disk leaves the directory it makes it in.
func TestTake_MakesTheDiskAfterACreationThatDidNotFinish(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	left := filepath.Join(dir, ".mica-volume.new-0123")
	require.NoError(t, os.Mkdir(left, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(left, "disk.img"), []byte("half"), 0o600))
	fsck(t, taken(t, c, dir, capacity).Image())
	assert.NoDirExists(t, left)
}

func TestTake_LeavesNothingWhenTheFormatFails(t *testing.T) {
	dir := t.TempDir()
	_, err := claimfile.New("/bin/false", claimfile.WithoutMountCheck()).Take(context.Background(), dir, capacity)
	require.Error(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// A directory nothing is mounted at is the kubelet's, on the node's own disk.
func TestTake_RefusesADirectoryNothingIsMountedAt(t *testing.T) {
	dir := t.TempDir()
	_, err := claimfile.New("mkfs.ext4").Take(context.Background(), dir, capacity)
	require.ErrorIs(t, err, machine.ErrClaimRefused)
	assert.ErrorContains(t, err, "nothing is mounted")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	// The control: a mount point is taken as one, and refused for what it holds.
	_, err = claimfile.New("mkfs.ext4").Take(context.Background(), "/proc", capacity)
	assert.NotContains(t, err.Error(), "nothing is mounted")
}

func TestTake_WithNoCapacityMakesNothing(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	_, err := c.Take(context.Background(), dir, 0)
	require.ErrorIs(t, err, machine.ErrClaimAbsent)
	require.NoError(t, taken(t, c, dir, capacity).Close())
	taken(t, c, dir, 0)
}

func TestTake_RefusesAClaimTooSmallForADisk(t *testing.T) {
	_, err := newClaims(t).Take(context.Background(), t.TempDir(), 20<<20)
	require.ErrorIs(t, err, machine.ErrClaimRefused)
}

func TestTake_GrowsWithTheClaimAndNeverShrinks(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	first := taken(t, c, dir, capacity)
	require.NoError(t, first.Close())
	size := func() int64 {
		info, err := os.Stat(image(dir))
		require.NoError(t, err)
		return info.Size()
	}
	was := size()
	require.NoError(t, taken(t, c, dir, 2*capacity).Close())
	assert.EqualValues(t, 2*capacity-16<<20, size())
	require.NoError(t, taken(t, c, dir, capacity).Close())
	assert.Greater(t, size(), was)
	again := taken(t, c, dir, 0)
	assert.Equal(t, first.Mark().Disk, again.Mark().Disk)
	fsck(t, image(dir))
}

func TestLock_IsHeldAsLongAsAnyoneHasTheFileOpen(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	first := taken(t, c, dir, capacity)
	fd, err := unix.FcntlInt(first.Lock().Fd(), unix.F_DUPFD_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, first.Close())
	_, err = c.Take(context.Background(), dir, capacity)
	require.ErrorIs(t, err, machine.ErrClaimHeld, "the supervisor's copy holds it")
	require.NoError(t, unix.Close(fd))
	taken(t, c, dir, capacity)
}

func TestRenew_IsReadBackByTheNextTake(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	first := taken(t, c, dir, capacity)
	made := first.Mark()
	require.NoError(t, first.Renew())
	attached := first.Mark()
	renewed, err := c.Renew(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, made.Disk, renewed.Disk)
	require.NoError(t, first.Close())
	assert.Equal(t, renewed, taken(t, c, dir, 0).Mark())
	assert.Len(t, map[string]bool{made.Generation: true, attached.Generation: true, renewed.Generation: true}, 3)
}

// The generation after a backup's is not the one the claim had after it.
func TestRenew_OnABackupPutBackIsNotWhatFollowedTheBackup(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	require.NoError(t, taken(t, c, dir, capacity).Close())
	record := filepath.Join(dir, ".mica-volume", "disk.json")
	backup, err := os.ReadFile(record)
	require.NoError(t, err)
	kept, err := c.Renew(context.Background(), dir)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(record, backup, 0o600))
	other, err := c.Renew(context.Background(), dir)
	require.NoError(t, err)
	assert.NotEqual(t, kept, other)
}

// What the kubelet does to every file of a claim for a Pod with an fsGroup is
// undone at the next attach.
func TestGive_MakesTheImageItsUsersAlone(t *testing.T) {
	c, dir := newClaims(t), t.TempDir()
	claim := taken(t, c, dir, capacity)
	require.NoError(t, os.Chmod(image(dir), 0o660))
	require.NoError(t, claim.Give(machine.User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}))
	info, err := os.Stat(image(dir))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// Another Pod can write the claim's filesystem, so nothing there is formatted
// again, followed out of the claim or opened as a device.
func TestTake_RefusesADiskThatIsNotWhole(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(outside, []byte("the node's"), 0o600))
	for name, breakIt := range map[string]func(t *testing.T, volume string){
		"short": func(t *testing.T, v string) { require.NoError(t, os.Truncate(filepath.Join(v, "disk.img"), 1<<20)) },
		"no ext4": func(t *testing.T, v string) {
			f, err := os.OpenFile(filepath.Join(v, "disk.img"), os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.WriteAt(make([]byte, 4096), 0)
			require.NoError(t, err)
			require.NoError(t, f.Close())
		},
		"no image":  func(t *testing.T, v string) { require.NoError(t, os.Remove(filepath.Join(v, "disk.img"))) },
		"no record": func(t *testing.T, v string) { require.NoError(t, os.Remove(filepath.Join(v, "disk.json"))) },
		"a record of another disk": func(t *testing.T, v string) {
			raw, err := json.Marshal(map[string]any{"format": 1, "disk": "other", "generation": 1})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(v, "disk.json"), raw, 0o600))
		},
		"a record of a later format": func(t *testing.T, v string) {
			require.NoError(t, os.WriteFile(filepath.Join(v, "disk.json"), []byte(`{"format":2}`), 0o600))
		},
		"a link out of the claim": func(t *testing.T, v string) {
			require.NoError(t, os.Remove(filepath.Join(v, "disk.img")))
			require.NoError(t, os.Symlink(outside, filepath.Join(v, "disk.img")))
		},
		"a pipe": func(t *testing.T, v string) {
			require.NoError(t, os.Remove(filepath.Join(v, "disk.json")))
			require.NoError(t, unix.Mkfifo(filepath.Join(v, "disk.json"), 0o600))
		},
		"a link in place of the directory": func(t *testing.T, v string) {
			require.NoError(t, os.Rename(v, v+"-moved"))
			require.NoError(t, os.Symlink(filepath.Base(v)+"-moved", v))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, dir := newClaims(t), t.TempDir()
			require.NoError(t, taken(t, c, dir, capacity).Close())
			volume := filepath.Join(dir, ".mica-volume")
			breakIt(t, volume)
			before := listing(t, dir)
			_, err := c.Take(context.Background(), dir, capacity)
			require.ErrorIs(t, err, machine.ErrClaimRefused)
			assert.Equal(t, before, listing(t, dir), "nothing of the claim is changed")
		})
	}
	raw, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, "the node's", string(raw))
}

// listing is every entry below dir with its mode and size.
func listing(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	require.NoError(t, filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && path != dir {
			b.WriteString(path + " " + info.Mode().String() + " " + info.ModTime().String() + "\n")
		}
		return err
	}))
	return b.String()
}

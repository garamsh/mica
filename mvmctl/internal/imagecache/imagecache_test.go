package imagecache_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/imagecache"
)

const size = 64 << 30

// desktop is a host whose own file system is ext4 without the verity feature, as a desktop
// distribution makes it. Its commands stand in for mkfs.ext4 and systemctl: mkfs.ext4 writes a
// mark into the file, and starting the unit mounts the file at the cache, which then takes
// fs-verity unless the kernel has none.
type desktop struct {
	root  string
	calls []string
	// hostVerity is whether the host's own file system takes fs-verity; fileVerity whether the
	// mounted file's does.
	hostVerity, fileVerity bool
	mounted                bool
	mkfsFails              bool
}

func newDesktop(t *testing.T) *desktop {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "var/lib"), 0o755))
	return &desktop{root: root, fileVerity: true}
}

func (d *desktop) host() imagecache.Host {
	return imagecache.Host{Root: d.root, Kernel: d, Commands: d}
}

func (d *desktop) cache() string { return filepath.Join(d.root, "var/lib/mvmd/images") }
func (d *desktop) file() string  { return filepath.Join(d.root, "var/lib/mvmd/images.ext4") }

func (d *desktop) Run(_ context.Context, name string, args ...string) (string, error) {
	d.calls = append(d.calls, name+" "+strings.Join(args, " "))
	switch {
	case name == "mkfs.ext4" && d.mkfsFails:
		return "", errors.New("mkfs.ext4: the device is busy")
	case name == "mkfs.ext4":
		f, err := os.OpenFile(args[len(args)-1], os.O_WRONLY, 0)
		if err != nil {
			return "", err
		}
		_, err = f.WriteString("ext4 with verity")
		return "", errors.Join(err, f.Close())
	case name == "systemctl" && strings.Join(args, " ") == "start "+imagecache.Unit:
		if _, err := os.Stat(d.file()); err != nil {
			return "", err
		}
		d.mounted = true
		return "", nil
	}
	return "", errors.New("unexpected command")
}

func (d *desktop) LandlockABI() (int, error) { return 6, nil }

func (d *desktop) FileSystem(dir string) (hostcheck.FileSystem, error) {
	if d.mounted && dir == d.cache() {
		return hostcheck.FileSystem{Dir: dir, Type: "ext4"}, nil
	}
	for {
		if _, err := os.Stat(dir); err == nil {
			return hostcheck.FileSystem{Dir: dir, Type: "ext4"}, nil
		}
		dir = filepath.Dir(dir)
	}
}

func (d *desktop) VerityEnables(dir string) (bool, error) {
	if d.mounted && dir == d.cache() {
		return d.fileVerity, nil
	}
	return d.hostVerity, nil
}

func TestEnsure_MakesAnExt4WithVerityInAFileAndMountsItAtTheCache(t *testing.T) {
	d := newDesktop(t)
	said, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"mkfs.ext4 -q -F -O verity -m 0 -L mvmd-images " + d.file(),
		"systemctl start var-lib-mvmd-images.mount",
	}, d.calls)
	info, err := os.Stat(d.file())
	require.NoError(t, err)
	assert.Equal(t, int64(size), info.Size(), "the file is the size asked for")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dir, err := os.Stat(d.cache())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dir.Mode().Perm(), "the cache keeps mvmd's mode")
	assert.Equal(t, "made "+d.file()+", a sparse ext4 of 64 GiB with the verity feature, and mounted it at "+d.cache()+" with var-lib-mvmd-images.mount", said)
}

func TestEnsure_DoesNothingMoreWhenRunAgain(t *testing.T) {
	d := newDesktop(t)
	_, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)
	d.calls = nil

	said, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)
	assert.Empty(t, d.calls, "a mounted cache that takes fs-verity needs nothing")
	assert.Contains(t, said, "takes fs-verity: no file system is made")
}

func TestEnsure_MountsAFileItMadeBeforeWithoutMakingItAgain(t *testing.T) {
	d := newDesktop(t)
	_, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)
	d.mounted, d.calls = false, nil

	said, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)
	assert.Equal(t, []string{"systemctl start var-lib-mvmd-images.mount"}, d.calls)
	assert.Equal(t, "mounted "+d.file()+" at "+d.cache()+" with var-lib-mvmd-images.mount", said)
}

func TestEnsure_MakesNothingWhereTheHostsFileSystemTakesVerity(t *testing.T) {
	d := newDesktop(t)
	d.hostVerity = true
	said, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err)
	assert.Empty(t, d.calls)
	assert.NoFileExists(t, d.file())
	assert.Equal(t, "the file system of "+d.cache()+" takes fs-verity: no file system is made", said)
}

func TestEnsure_RefusesToHideACacheThatHoldsEntries(t *testing.T) {
	d := newDesktop(t)
	require.NoError(t, os.MkdirAll(d.cache(), 0o700))
	_, err := d.host().Ensure(context.Background(), size)
	require.NoError(t, err, "the control: an empty directory is mounted over")

	d = newDesktop(t)
	require.NoError(t, os.MkdirAll(filepath.Join(d.cache(), "blobs"), 0o700))
	_, err = d.host().Ensure(context.Background(), size)
	require.EqualError(t, err, d.cache()+" holds 1 entries, which a file system mounted over it would hide: move them out of it, then run this again")
	assert.Empty(t, d.calls)
	assert.NoFileExists(t, d.file())
}

func TestEnsure_RemovesTheFileWhenMkfsFails(t *testing.T) {
	d := newDesktop(t)
	d.mkfsFails = true
	_, err := d.host().Ensure(context.Background(), size)
	require.ErrorContains(t, err, "make the image cache's file system: mkfs.ext4: the device is busy")
	assert.NoFileExists(t, d.file(), "a run again makes the file afresh")
}

func TestEnsure_RefusesAFileSmallerThanAConversionsOutput(t *testing.T) {
	d := newDesktop(t)
	_, err := d.host().Ensure(context.Background(), imagecache.MinBytes)
	require.NoError(t, err, "the control: the least size is taken")

	d = newDesktop(t)
	_, err = d.host().Ensure(context.Background(), 4<<30)
	require.EqualError(t, err, "the image cache's file system must hold at least 8 GiB, the conversion output a pull stages in it; 4 GiB was asked for")
	assert.NoFileExists(t, d.file())
}

func TestEnsure_FailsWhenTheMountedFileSystemTakesNoVerity(t *testing.T) {
	d := newDesktop(t)
	d.fileVerity = false
	_, err := d.host().Ensure(context.Background(), size)
	require.EqualError(t, err, d.file()+" is mounted at "+d.cache()+" and takes no fs-verity: boot a kernel built with CONFIG_FS_VERITY")
}

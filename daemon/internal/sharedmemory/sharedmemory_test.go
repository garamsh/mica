package sharedmemory_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/sharedmemory"
)

// me is the user running the tests, the one a test can give a file to.
var me = machine.User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}

// onTmpfs is a directory of the test's own on a tmpfs.
func onTmpfs(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "mica-shared-test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestNew_RefusesADirectoryThatIsNotOnATmpfs(t *testing.T) {
	_, err := sharedmemory.New("/proc/self")
	require.ErrorContains(t, err, "not on a tmpfs")
	_, err = sharedmemory.New("relative")
	require.ErrorContains(t, err, "not an absolute")

	_, err = sharedmemory.New(filepath.Join(onTmpfs(t), "shared"))
	require.NoError(t, err, "control: one that is on a tmpfs, made when it is not there")
}

func TestMake_IsANewEmptyFileWhoseMemoryIsAlreadyTaken(t *testing.T) {
	root := onTmpfs(t)
	d, err := sharedmemory.New(root)
	require.NoError(t, err)
	require.NoError(t, d.Make("m1", me, 20<<20))

	path := filepath.Join(root, "m1", "memory")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(32<<20), info.Size(), "2 MiB and the 20 asked for, up to a multiple of 16 MiB")
	assert.Equal(t, os.FileMode(0o600), info.Mode())
	assert.Equal(t, info.Size(), info.Sys().(*syscall.Stat_t).Blocks*512, "no page is left for a guest's write to find missing")

	require.NoError(t, os.WriteFile(path, []byte("a frame of the last screen"), 0o600))
	require.NoError(t, d.Make("m1", me, 20<<20))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, raw, 32<<20)
	assert.Zero(t, countNonZero(raw[:4096])+countNonZero(raw[8192:]), "nothing but the header is in a file made again")
}

func countNonZero(b []byte) (n int) {
	for _, c := range b {
		if c != 0 {
			n++
		}
	}
	return n
}

// The figures are what `ndctl create-namespace -m devdax -M mem -a 2M` had the guest's
// kernel write on a file of 96 MiB, read from the file, and so is the checksum's form.
func TestMake_WritesTheHeaderTheGuestsKernelLooksFor(t *testing.T) {
	root := onTmpfs(t)
	d, err := sharedmemory.New(root)
	require.NoError(t, err)
	require.NoError(t, d.Make("m1", me, 94<<20))
	f, err := os.Open(filepath.Join(root, "m1", "memory"))
	require.NoError(t, err)
	defer f.Close()
	b := make([]byte, 4096)
	_, err = f.ReadAt(b, 4096)
	require.NoError(t, err)

	le := binary.LittleEndian
	assert.Equal(t, "NVDIMM_DAX_INFO\x00", string(b[:16]))
	assert.NotZero(t, countNonZero(b[16:32]), "the namespace has a UUID")
	assert.Zero(t, countNonZero(b[32:52]), "no parent, no flags")
	assert.Equal(t, []uint16{1, 4}, []uint16{le.Uint16(b[52:]), le.Uint16(b[54:])}, "version")
	assert.Equal(t, uint64(2097152), le.Uint64(b[56:]), "where the data begins")
	assert.Equal(t, uint64(24064), le.Uint64(b[64:]), "pages")
	assert.Equal(t, []uint32{1, 0, 0, 2097152, 4096}, []uint32{le.Uint32(b[72:]), le.Uint32(b[76:]), le.Uint32(b[80:]), le.Uint32(b[84:]), le.Uint32(b[88:])}, "mode, pads, alignment, page size")
	assert.Equal(t, uint16(64), le.Uint16(b[92:]))
	assert.Zero(t, countNonZero(b[94:4088]))

	var lo uint32
	var hi uint64
	for i := 0; i < 4088; i += 4 {
		lo += le.Uint32(b[i:])
		hi += uint64(lo)
	}
	// The two words of the checksum itself count as zero.
	hi += 2 * uint64(lo)
	assert.Equal(t, hi<<32|uint64(lo), le.Uint64(b[4088:]))
}

func TestMake_RefusesWhatTheHostHasNoMemoryForAndKeepsWhatIsThere(t *testing.T) {
	root := onTmpfs(t)
	d, err := sharedmemory.New(root)
	require.NoError(t, err)
	require.NoError(t, d.Make("m1", me, 1<<20))
	before, err := os.Stat(filepath.Join(root, "m1", "memory"))
	require.NoError(t, err)

	require.Error(t, d.Make("m1", me, 0))
	require.ErrorIs(t, d.Make("m1", me, 1<<40), syscall.ENOSPC, "a tebibyte is more than the tmpfs holds")

	after, err := os.Stat(filepath.Join(root, "m1", "memory"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
	entries, err := os.ReadDir(filepath.Join(root, "m1"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "nothing of the refused one is left")
}

func TestDirectory_AMachineNamesNoOtherDirectory(t *testing.T) {
	root := onTmpfs(t)
	d, err := sharedmemory.New(filepath.Join(root, "shared"))
	require.NoError(t, err)
	for _, id := range []machine.MachineID{"", ".", "..", "../x", "a/b", "a\x00b"} {
		_, err := d.Dir(id)
		assert.Error(t, err, "%q", id)
		assert.Error(t, d.Make(id, me, 1), "%q", id)
		assert.Error(t, d.Remove(id), "%q", id)
		assert.Error(t, d.Release(id), "%q", id)
	}
	_, err = d.Dir("m1")
	assert.NoError(t, err, "control: a plain name")
}

func TestRemoveAndRelease_AreRepeatable(t *testing.T) {
	root := onTmpfs(t)
	d, err := sharedmemory.New(root)
	require.NoError(t, err)
	require.NoError(t, d.Make("m1", me, 1))
	for range 2 {
		require.NoError(t, d.Remove("m1"))
		assert.NoFileExists(t, filepath.Join(root, "m1", "memory"))
		assert.DirExists(t, filepath.Join(root, "m1"), "the VMM's root holds the directory while it runs")
	}
	for range 2 {
		require.NoError(t, d.Release("m1"))
		assert.NoDirExists(t, filepath.Join(root, "m1"))
	}
}

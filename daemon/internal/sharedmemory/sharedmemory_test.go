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
	"github.com/garamsh/mica/daemon/internal/nstest"
	"github.com/garamsh/mica/daemon/internal/sharedmemory"
)

const plenty = 1 << 40

// guest is the user a file is given to.
var guest = machine.User{UID: 1000, GID: 1000}

func available(bytes uint64) func() (uint64, error) {
	return func() (uint64, error) { return bytes, nil }
}

func newDirectory(t *testing.T, limit uint64) (*sharedmemory.Directory, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "shared")
	d, err := sharedmemory.New(root, limit, available(plenty))
	require.NoError(t, err)
	t.Cleanup(func() {
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		for _, e := range entries {
			assert.NoError(t, d.Release(machine.MachineID(e.Name())))
		}
	})
	return d, root
}

func TestNew_RefusesADirectoryAnotherUserMayChange(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		_, err := sharedmemory.New("relative", plenty, available(plenty))
		require.ErrorContains(t, err, "not an absolute")

		dir := t.TempDir()
		open := filepath.Join(dir, "open")
		require.NoError(t, os.Mkdir(open, 0o700))
		_, err = sharedmemory.New(open, plenty, available(plenty))
		require.NoError(t, err, "control: one that is there and is micad's alone")
		require.NoError(t, os.Chmod(open, 0o777))
		_, err = sharedmemory.New(open, plenty, available(plenty))
		require.ErrorContains(t, err, "only micad's user")

		require.NoError(t, os.Chmod(open, 0o700))
		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(open, link))
		_, err = sharedmemory.New(link, plenty, available(plenty))
		require.ErrorContains(t, err, "not a directory")
		require.NoError(t, os.Chown(open, 1000, 1000))
		_, err = sharedmemory.New(open, plenty, available(plenty))
		require.ErrorContains(t, err, "only micad's user")
	})
}

func TestMake_IsANewEmptyFileWhoseMemoryIsAlreadyTaken(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		require.NoError(t, d.Make("m1", guest, 20<<20))

		path := filepath.Join(root, "m1", "memory")
		info, err := os.Stat(path)
		require.NoError(t, err)
		st := info.Sys().(*syscall.Stat_t)
		assert.Equal(t, int64(32<<20), info.Size(), "2 MiB and the 20 asked for, up to a multiple of 16 MiB")
		assert.Equal(t, os.FileMode(0o600), info.Mode())
		assert.Equal(t, []uint32{1000, 1000}, []uint32{st.Uid, st.Gid})
		assert.Equal(t, info.Size(), st.Blocks*512, "no page is left for a guest's write to find missing")

		require.NoError(t, os.WriteFile(path, []byte("a frame of the last screen"), 0o600))
		require.NoError(t, d.Make("m1", guest, 20<<20))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Len(t, raw, 32<<20)
		assert.Zero(t, countNonZero(raw[:4096])+countNonZero(raw[8192:]), "nothing but the header is in a file made again")
	})
}

func TestMake_AMachineTakesNoMemoryBeyondItsFile(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		require.NoError(t, d.Make("m1", guest, 1<<20))
		f, err := os.OpenFile(filepath.Join(root, "m1", "memory"), os.O_WRONLY|os.O_APPEND, 0)
		require.NoError(t, err)
		_, err = f.Write([]byte("x"))
		require.ErrorIs(t, err, syscall.ENOSPC)

		require.Error(t, d.Make("m1", guest, 1<<20), "a VMM still has the old file")
		require.NoError(t, d.Make("m2", guest, 1<<20), "another Machine is not touched")
		require.NoError(t, f.Close())
		require.NoError(t, d.Make("m1", guest, 1<<20), "control: once it has let go")
	})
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
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		require.NoError(t, d.Make("m1", guest, 94<<20))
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
	})
}

func TestMake_RefusesWhatTheNodeHasNoRoomFor(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 48<<20)
		require.NoError(t, d.Make("m1", guest, 1<<20))
		require.NoError(t, d.Make("m2", guest, 1<<20))
		before, err := os.Stat(filepath.Join(root, "m1", "memory"))
		require.NoError(t, err)

		require.Error(t, d.Make("m1", guest, 0))
		require.ErrorIs(t, d.Make("m1", guest, 32<<20), sharedmemory.ErrLimit, "48 MiB beside the 16 of the other")
		require.ErrorIs(t, d.Make("m1", guest, 1<<63), sharedmemory.ErrLimit)
		after, err := os.Stat(filepath.Join(root, "m1", "memory"))
		require.NoError(t, err)
		assert.True(t, os.SameFile(before, after), "a call over the limit leaves what is there")

		require.NoError(t, d.Make("m3", guest, 1<<20), "control: up to the limit")
		require.ErrorIs(t, d.Make("m4", guest, 1<<20), sharedmemory.ErrLimit)
		require.NoError(t, d.Remove("m2"))
		require.NoError(t, d.Make("m4", guest, 1<<20), "what was removed counts no more")

		low, err := sharedmemory.New(root, 1<<30, available(16<<20-1))
		require.NoError(t, err)
		require.ErrorIs(t, low.Make("m1", guest, 1<<20), sharedmemory.ErrNoMemory)
	})
}

func TestDir_AfterARestartKeepsTheMachinesFile(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 16<<20)
		require.NoError(t, d.Make("m1", guest, 1<<20))

		again, err := sharedmemory.New(root, 16<<20, available(plenty))
		require.NoError(t, err)
		dir, err := again.Dir("m1")
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dir, "memory"))
		require.ErrorIs(t, again.Make("m2", guest, 1<<20), sharedmemory.ErrLimit, "it still counts")
	})
}

func TestDirectory_AMachineNamesNoOtherDirectory(t *testing.T) {
	d, err := sharedmemory.New(filepath.Join(t.TempDir(), "shared"), plenty, available(plenty))
	require.NoError(t, err)
	for _, id := range []machine.MachineID{"", ".", "..", "../x", "a/b", "a\x00b"} {
		_, err := d.Dir(id)
		assert.ErrorContains(t, err, "is not a directory name", "%q", id)
		assert.ErrorContains(t, d.Make(id, guest, 1), "is not a directory name", "%q", id)
		assert.ErrorContains(t, d.Remove(id), "is not a directory name", "%q", id)
		assert.ErrorContains(t, d.Release(id), "is not a directory name", "%q", id)
	}
}

func TestRemoveAndRelease_AreRepeatable(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		require.NoError(t, d.Make("m1", guest, 1))
		for range 2 {
			require.NoError(t, d.Remove("m1"))
			assert.NoFileExists(t, filepath.Join(root, "m1", "memory"))
			assert.DirExists(t, filepath.Join(root, "m1"), "the VMM's root holds the directory while it runs")
		}
		for range 2 {
			require.NoError(t, d.Release("m1"))
			assert.NoDirExists(t, filepath.Join(root, "m1"))
			require.NoError(t, d.Remove("m1"))
		}
	})
}

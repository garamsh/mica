package sharedmemory_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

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
	d, err := sharedmemory.New(root, "/state", limit, available(plenty))
	require.NoError(t, err)
	t.Cleanup(func() {
		ids, err := d.List()
		require.NoError(t, err)
		for _, id := range ids {
			assert.NoError(t, d.Release(id))
		}
		for _, held := range aside(t, root) {
			assert.NoError(t, unix.Unmount(held, unix.MNT_DETACH))
		}
		_ = d.Close() // A test may have closed it.
	})
	return d, root
}

// aside is where what readers hold of earlier runs is mounted.
func aside(t *testing.T, root string) []string {
	t.Helper()
	held, err := filepath.Glob(filepath.Join(root, ".held", "*"))
	require.NoError(t, err)
	return held
}

// Everything in the directory is micad's to unmount and remove at a start, so it must be its own.
func TestNew_RefusesADirectoryOfAnotherMicadOrOfNone(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 16<<20)
		dirs(t, d, "m1")
		require.NoError(t, d.Make("m1", guest, 1<<20))
		_, err := sharedmemory.New(root, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "another micad runs with it", "whatever its state directory is")
		require.NoError(t, d.Close())
		_, err = sharedmemory.New(root, "/other", plenty, available(plenty))
		require.ErrorContains(t, err, `whose state_dir is "/state", not "/other"`)
		assert.FileExists(t, filepath.Join(root, "m1", "memory"))
		again, err := sharedmemory.New(root, "/state", plenty, available(plenty))
		require.NoError(t, err, "control: its own micad has it again")
		require.NoError(t, again.Close())

		used := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(used, "service"), 0o755))
		_, err = sharedmemory.New(used, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, `holds "service"`)
		entries, err := os.ReadDir(used)
		require.NoError(t, err)
		require.Len(t, entries, 1, "and nothing is put in it")
		// A mark with no owner in it, as a micad leaves that ended while it made it, says nothing.
		require.NoError(t, os.WriteFile(filepath.Join(used, ".owner"), nil, 0o600))
		_, err = sharedmemory.New(used, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "is empty")
		require.NoError(t, os.Remove(filepath.Join(used, "service")))
		empty, err := sharedmemory.New(used, "/state", plenty, available(plenty))
		require.NoError(t, err)
		require.NoError(t, empty.Close())
	})
}

func TestNew_RefusesADirectoryAnotherUserMayChange(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		_, err := sharedmemory.New("relative", "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "not an absolute")

		dir := t.TempDir()
		open := filepath.Join(dir, "open")
		require.NoError(t, os.Mkdir(open, 0o700))
		d, err := sharedmemory.New(open, "/state", plenty, available(plenty))
		require.NoError(t, err, "control: one that is there and is micad's alone")
		require.NoError(t, d.Close())
		require.NoError(t, os.Chmod(open, 0o777))
		_, err = sharedmemory.New(open, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "only micad's user")

		require.NoError(t, os.Chmod(open, 0o700))
		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(open, link))
		_, err = sharedmemory.New(link, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "not a directory")
		require.NoError(t, os.Chown(open, 1000, 1000))
		_, err = sharedmemory.New(open, "/state", plenty, available(plenty))
		require.ErrorContains(t, err, "only micad's user")
	})
}

// dirs makes the Machines' directories, as their starts do.
func dirs(t *testing.T, d *sharedmemory.Directory, ids ...machine.MachineID) {
	t.Helper()
	for _, id := range ids {
		_, err := d.Dir(id)
		require.NoError(t, err)
	}
}

// A micad that lost the mounts must not make a file the VMM does not see.
func TestDirectory_AMachineWithoutItsMountIsLost(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		_, err := d.Open("m1")
		require.ErrorIs(t, err, machine.ErrSharedMemoryLost)
		require.ErrorIs(t, d.Make("m1", guest, 1<<20), machine.ErrSharedMemoryLost, "none was made")
		require.NoError(t, os.Mkdir(filepath.Join(root, "m1"), 0o711))
		require.ErrorIs(t, d.Make("m1", guest, 1<<20), machine.ErrSharedMemoryLost, "the directory is there and its mount is not")
		entries, err := os.ReadDir(filepath.Join(root, "m1"))
		require.NoError(t, err)
		assert.Empty(t, entries)
		ids, err := d.List()
		require.NoError(t, err)
		assert.Equal(t, []machine.MachineID{"m1"}, ids)

		dirs(t, d, "m1")
		_, err = d.Open("m1")
		require.ErrorIs(t, err, machine.ErrSharedMemoryLost, "no memory was made yet")
		require.NoError(t, d.Make("m1", guest, 1<<20), "control: the next start makes the mount")
	})
}

func TestOpen_IsForReadingAloneAndDoesNotHoldUpTheNextStart(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 32<<20)
		dirs(t, d, "m1")
		require.NoError(t, d.Make("m1", guest, 1<<20))
		require.NoError(t, os.WriteFile(filepath.Join(root, "m1", "memory"), []byte("a frame"), 0o600))
		f, err := d.Open("m1")
		require.NoError(t, err)
		defer f.Close()
		b := make([]byte, 7)
		_, err = f.ReadAt(b, 0)
		require.NoError(t, err)
		assert.Equal(t, "a frame", string(b))
		_, err = f.WriteAt(b, 0)
		require.ErrorIs(t, err, syscall.EBADF)
		require.Error(t, f.Truncate(0))

		require.NoError(t, d.Remove("m1"))
		dirs(t, d, "m1")
		require.NoError(t, d.Make("m1", guest, 1<<20), "a reader still has the file of the run before")
		_, err = f.ReadAt(b, 0)
		require.NoError(t, err)
		assert.Equal(t, "a frame", string(b), "and keeps it")
	})
}

// Each start mounts another tmpfs. What a reader has of those before still takes the host's memory.
func TestMake_MemoryAReaderHasOfEarlierRunsCounts(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 48<<20)
		var held []*os.File
		for range 2 {
			dirs(t, d, "m1")
			require.NoError(t, d.Make("m1", guest, 1<<20))
			f, err := d.Open("m1")
			require.NoError(t, err)
			defer f.Close()
			held = append(held, f)
		}
		require.NoError(t, d.Release("m1"))
		assert.NoDirExists(t, filepath.Join(root, "m1"))
		ids, err := d.List()
		require.NoError(t, err)
		assert.Empty(t, ids, "what is held is no Machine")
		dirs(t, d, "m1", "m2")
		require.NoError(t, d.Make("m1", guest, 1<<20), "control: up to the limit")
		require.ErrorIs(t, d.Make("m2", guest, 1<<20), sharedmemory.ErrLimit)

		require.NoError(t, d.Close())
		again, err := sharedmemory.New(root, "/state", 48<<20, available(plenty))
		require.NoError(t, err)
		require.ErrorIs(t, again.Make("m2", guest, 1<<20), sharedmemory.ErrLimit, "also after a restart of micad")
		require.Len(t, aside(t, root), 2)
		require.NoError(t, held[0].Close())
		require.NoError(t, again.Make("m2", guest, 1<<20), "a reader let one go")
		assert.Len(t, aside(t, root), 1)
		require.NoError(t, again.Close())
	})
}

// A reader closes its descriptor when it likes, also after the Machine was given other memory.
func TestMake_MemoryAReaderStillHasCountsAndDoesNotHoldUpTheNext(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, _ := newDirectory(t, 64<<20)
		dirs(t, d, "m1", "m2", "m3")
		require.NoError(t, d.Make("m1", guest, 1<<20))
		f, err := d.Open("m1")
		require.NoError(t, err)
		require.NoError(t, d.Remove("m1"))

		require.ErrorIs(t, d.Make("m1", guest, 49<<20), sharedmemory.ErrLimit, "64 MiB, and 16 of the Machine's own a reader has")
		require.NoError(t, d.Make("m1", guest, 17<<20), "the VMM still runs, so the mount is the same")
		require.NoError(t, d.Make("m2", guest, 1<<20))
		require.ErrorIs(t, d.Make("m3", guest, 1<<20), sharedmemory.ErrLimit, "16 MiB a reader has, 32 and 16")

		require.NoError(t, d.Remove("m1"))
		require.ErrorIs(t, d.Make("m3", guest, 33<<20), sharedmemory.ErrLimit, "48 MiB, and the reader has its 16 yet")
		require.NoError(t, f.Close())
		require.NoError(t, d.Make("m3", guest, 33<<20))
	})
}

func TestMake_IsANewEmptyFileWhoseMemoryIsAlreadyTaken(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 1<<30)
		dirs(t, d, "m1", "m2")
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
		dirs(t, d, "m1", "m2")
		require.NoError(t, d.Make("m1", guest, 1<<20))
		f, err := os.OpenFile(filepath.Join(root, "m1", "memory"), os.O_WRONLY|os.O_APPEND, 0)
		require.NoError(t, err)
		_, err = f.Write([]byte("x"))
		require.ErrorIs(t, err, syscall.ENOSPC)

		require.NoError(t, d.Make("m1", guest, 1<<20))
		require.NoError(t, d.Make("m2", guest, 1<<20))
		_, err = f.Write([]byte("x"))
		require.ErrorIs(t, err, syscall.ENOSPC, "nor through the file it had before")
		require.NoError(t, f.Close())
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
		dirs(t, d, "m1", "m2")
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
		dirs(t, d, "m1", "m2", "m3", "m4")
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

		require.NoError(t, d.Close())
		low, err := sharedmemory.New(root, "/state", 1<<30, available(16<<20-1))
		require.NoError(t, err)
		require.ErrorIs(t, low.Make("m1", guest, 1<<20), sharedmemory.ErrNoMemory)
		require.NoError(t, low.Close())
	})
}

func TestDirectory_AfterARestartOfMicadHasTheMachinesFile(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		d, root := newDirectory(t, 16<<20)
		dirs(t, d, "m1", "m2")
		require.NoError(t, d.Make("m1", guest, 1<<20))

		require.NoError(t, d.Close())
		again, err := sharedmemory.New(root, "/state", 16<<20, available(plenty))
		require.NoError(t, err)
		f, err := again.Open("m1")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.ErrorIs(t, again.Make("m2", guest, 1<<20), sharedmemory.ErrLimit, "it still counts")
		require.NoError(t, again.Close())
	})
}

func TestDirectory_AMachineNamesNoOtherDirectory(t *testing.T) {
	d, err := sharedmemory.New(filepath.Join(t.TempDir(), "shared"), "/state", plenty, available(plenty))
	require.NoError(t, err)
	for _, id := range []machine.MachineID{"", ".", "..", ".held", ".owner", "../x", "a/b", "a\x00b"} {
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
		dirs(t, d, "m1", "m2")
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

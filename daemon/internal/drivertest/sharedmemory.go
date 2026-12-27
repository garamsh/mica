package drivertest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/sharedmemory"
)

// AMachineGetsSharedMemoryAndItsSnapshotRestoresOverANewFile gives a booted Machine shared memory,
// snapshots it, ends it and removes its file, and restores the snapshot as a new Machine over a new,
// empty one, which is then taken away again. The Guest Agent answers after each step. A Driver that
// reports no shared-memory capability is held to refusing the operations instead.
//
// What the guest does with the device is not seen here: the Guest Agent has no call for it yet.
func AMachineGetsSharedMemoryAndItsSnapshotRestoresOverANewFile(t *testing.T, s Subject) {
	dir := tempDir(t, "dtshm")
	runs := RunDirs{}
	for _, id := range []machine.MachineID{"m1", "m2"} {
		runs[id] = filepath.Join(dir, "run-"+string(id))
		require.NoError(t, os.Mkdir(runs[id], 0o700))
	}
	store := filepath.Join(dir, "store")
	require.NoError(t, os.Mkdir(store, 0o700))
	d := s.Driver(t, runs)
	tmpfs, err := os.MkdirTemp("/dev/shm", "dtshm")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tmpfs) })
	shared, err := sharedmemory.New(filepath.Join(tmpfs, "shared"))
	require.NoError(t, err)
	me := machine.User{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	dirOf := func(id machine.MachineID) string {
		path, err := shared.Dir(id)
		require.NoError(t, err)
		return path
	}

	image, root := diskFile(t, dir, "image", true), diskFile(t, dir, "root", false)
	image.Disk = ""
	devices := []machine.BlockDevice{image, root}
	spec := machine.BootSpec{Kernel: s.Kernel, Devices: devices, Resources: resources, RunDir: runs["m1"], SharedDir: dirOf("m1")}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := d.Describe(ctx, "m1", spec)
	require.NoError(t, err)
	first := startLogged(t, s, p.For(spec), runs["m1"])
	require.NoError(t, d.Boot(ctx, "m1", spec))

	guest := s.Guest(d)
	answers := func(id machine.MachineID) func() bool {
		return func() bool { return healthy(ctx, guest, id, 5*time.Second) }
	}
	require.Eventually(t, answers("m1"), time.Minute, 200*time.Millisecond, "the Guest Agent never answered on the first Machine")

	if !has(d, machine.CapabilitySharedMemory) {
		assert.ErrorIs(t, d.AttachSharedMemory(ctx, "m1"), machine.ErrUnsupported, "AttachSharedMemory")
		assert.ErrorIs(t, d.DetachSharedMemory(ctx, "m1"), machine.ErrUnsupported, "DetachSharedMemory")
		_, err := d.HasSharedMemory(ctx, "m1")
		assert.ErrorIs(t, err, machine.ErrUnsupported, "HasSharedMemory")
		return
	}
	holds := func(id machine.MachineID) bool {
		held, err := d.HasSharedMemory(ctx, id)
		require.NoError(t, err)
		return held
	}
	require.False(t, holds("m1"))
	require.Error(t, d.AttachSharedMemory(ctx, "m1"), "control: the VMM opens the file, and there is none")
	require.False(t, holds("m1"))

	require.NoError(t, shared.Make("m1", me, 30<<20))
	require.NoError(t, d.AttachSharedMemory(ctx, "m1"))
	require.True(t, holds("m1"))
	require.True(t, answers("m1")(), "the guest still answers with the memory attached")

	require.NoError(t, d.Pause(ctx, "m1"))
	taken, err := d.Snapshot(ctx, "m1")
	require.NoError(t, err)
	var held []string
	for _, f := range taken.Files {
		to := filepath.Join(store, filepath.Base(f))
		require.NoError(t, os.Rename(f, to))
		held = append(held, to)
	}
	root2 := diskFile(t, dir, "root2", false)
	raw, err := os.ReadFile(root.Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(root2.Path, raw, 0o600))
	require.NoError(t, first.Kill())
	<-first.Exited()
	require.NoError(t, shared.Release("m1"))

	require.NoError(t, shared.Make("m2", me, 30<<20))
	spec2 := machine.BootSpec{Kernel: s.Kernel, Devices: []machine.BlockDevice{image, root2}, Resources: resources, RunDir: runs["m2"], SharedDir: dirOf("m2")}
	p2, err := d.DescribeRestore(ctx, "m2", spec2, held)
	require.NoError(t, err)
	startLogged(t, s, p2.For(spec2), runs["m2"])
	require.NoError(t, d.Restore(ctx, "m2", spec2))
	require.True(t, holds("m2"), "the snapshot recorded the device")
	require.NoError(t, d.Resume(ctx, "m2"))
	require.Eventually(t, answers("m2"), time.Minute, 200*time.Millisecond, "the Guest Agent never answered on the restored Machine")

	require.NoError(t, d.DetachSharedMemory(ctx, "m2"))
	assert.False(t, holds("m2"))
	assert.True(t, answers("m2")(), "the guest still answers after the detach")
}

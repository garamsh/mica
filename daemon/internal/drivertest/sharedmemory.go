package drivertest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/hostcapacity"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/nstest"
	"github.com/garamsh/mica/daemon/internal/sharedmemory"
)

// AMachineGetsSharedMemoryAndItsSnapshotRestoresOverANewFile gives a booted Machine shared memory,
// snapshots it, ends it and removes its file, and restores the snapshot as a new Machine over a new,
// empty one, which is then released and taken away again. The guest finds the device by the header
// alone, and the Guest Agent answers after each step.
//
// What a program of the guest reads and writes in the memory is not seen here.
func AMachineGetsSharedMemoryAndItsSnapshotRestoresOverANewFile(t *testing.T, s Subject) {
	// A Machine's shared memory is a mount.
	nstest.Run(t, func(t *testing.T) { sharedMemoryScenario(t, s) })
}

func sharedMemoryScenario(t *testing.T, s Subject) {
	dir := tempDir(t, "dtshm")
	runs := RunDirs{}
	for _, id := range []machine.MachineID{"m1", "m2"} {
		runs[id] = filepath.Join(dir, "run-"+string(id))
		require.NoError(t, os.Mkdir(runs[id], 0o700))
	}
	store := filepath.Join(dir, "store")
	require.NoError(t, os.Mkdir(store, 0o700))
	d := s.Driver(t, runs)
	shared, err := sharedmemory.New(filepath.Join(dir, "shared"), dir, 1<<30, hostcapacity.AvailableMemory)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, errors.Join(shared.Release("m1"), shared.Release("m2"))) })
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
	require.NoError(t, guest.FindSharedMemory(ctx, "m1"))
	require.NoError(t, guest.FindSharedMemory(ctx, "m1"), "a repeat")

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

	dir2 := dirOf("m2")
	require.NoError(t, shared.Make("m2", me, 30<<20))
	spec2 := machine.BootSpec{Kernel: s.Kernel, Devices: []machine.BlockDevice{image, root2}, Resources: resources, RunDir: runs["m2"], SharedDir: dir2}
	p2, err := d.DescribeRestore(ctx, "m2", spec2, held)
	require.NoError(t, err)
	startLogged(t, s, p2.For(spec2), runs["m2"])
	require.NoError(t, d.Restore(ctx, "m2", spec2))
	require.True(t, holds("m2"), "the snapshot recorded the device")
	require.NoError(t, d.Resume(ctx, "m2"))
	require.Eventually(t, answers("m2"), time.Minute, 200*time.Millisecond, "the Guest Agent never answered on the restored Machine")

	require.NoError(t, guest.FindSharedMemory(ctx, "m2"), "the restored guest still has the device")
	require.NoError(t, guest.ReleaseSharedMemory(ctx, "m2"))
	require.NoError(t, d.DetachSharedMemory(ctx, "m2"))
	assert.False(t, holds("m2"))
	assert.Error(t, guest.FindSharedMemory(ctx, "m2"), "a rescan finds nothing after the detach")
	assert.True(t, answers("m2")(), "the guest still answers after the detach")
}

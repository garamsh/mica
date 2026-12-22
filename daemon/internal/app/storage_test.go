package app_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/app"
	"github.com/garamsh/mica/daemon/internal/nstest"
)

func TestStorage_TheFirecrackerNodeKeepsDisksAndSnapshotsInItsStateDirectory(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		memory := testConfig(t)
		_, err := app.New(memory)
		require.NoError(t, err)
		for _, name := range []string{"disks", "snapshots", "disk-snapshots"} {
			assert.NoDirExists(t, filepath.Join(memory.StateDir, name), "control: the memory config opens no "+name)
		}

		cfg := firecrackerConfig(t)
		_, err = app.New(cfg)
		require.NoError(t, err)
		info, err := os.Stat(filepath.Join(cfg.StateDir, "disks"))
		require.NoError(t, err, "the Disk keeps its files in disks")
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "only the daemon lists the root disks")
		assert.DirExists(t, filepath.Join(cfg.StateDir, "snapshots"), "the Snapshot Store keeps its files in snapshots")
		assert.DirExists(t, filepath.Join(cfg.StateDir, "snapshots", "staging"))
		assert.DirExists(t, filepath.Join(cfg.StateDir, "disk-snapshots", "staging"), "the Disk Snapshot Store keeps its files in disk-snapshots")
	})
}

func TestStorage_ANodeWhoseStorageCannotBeOpenedDoesNotStart(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		tests := []struct {
			name   string
			damage func(t *testing.T, cfg *app.Config) (repair func())
			reason string
		}{
			{"a disk directory that is a file", occupy("disks"), "the disk directory"},
			{"a snapshot directory that is a file", occupy("snapshots"), "the Snapshot Store"},
			{"a disk snapshot directory that is a file", occupy("disk-snapshots"), "the Disk Snapshot Store"},
			{"a mkfs.ext4 that fails its check", func(t *testing.T, cfg *app.Config) func() {
				good, err := os.ReadFile(cfg.Disk.MKFS)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(cfg.Disk.MKFS, []byte("#!/bin/sh\nexit 1\n"), 0o700))
				return func() { require.NoError(t, os.WriteFile(cfg.Disk.MKFS, good, 0o700)) }
			}, "mkfs.ext4 not available"},
			{"a mkfs.ext4 that is not there", func(t *testing.T, cfg *app.Config) func() {
				good := cfg.Disk.MKFS
				cfg.Disk = &app.DiskConfig{MKFS: filepath.Join(filepath.Dir(good), "absent")}
				return func() { cfg.Disk = &app.DiskConfig{MKFS: good} }
			}, "mkfs.ext4 not available"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := firecrackerConfig(t)
				require.NoError(t, os.MkdirAll(cfg.StateDir, 0o700))
				repair := tt.damage(t, &cfg)

				_, err := app.New(cfg)
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.reason)

				// The control: with only that input repaired the same node starts,
				// and the refusal above closed the database it had opened.
				repair()
				_, err = app.New(cfg)
				require.NoError(t, err)
			})
		}
	})
}

// A Put reads the Driver's state files and does not rename them (ADR 0150), so
// the run directories may be on another file system than the snapshots.
func TestStorage_ANodeWhoseRunDirectoriesAreOnAnotherFileSystemStarts(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		cfg := firecrackerConfig(t)
		require.NoError(t, os.MkdirAll(cfg.StateDir, 0o700))
		other, err := os.MkdirTemp("/dev/shm", "mica-runs-")
		require.NoError(t, err, "this test needs a second file system, and /dev/shm is it")
		t.Cleanup(func() { _ = os.RemoveAll(other) })
		require.NotEqual(t, deviceOf(t, other), deviceOf(t, cfg.StateDir), "the run directories must be on a different file system than the state directory")
		cfg.Supervision.Dir = other

		_, err = app.New(cfg)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(cfg.StateDir, "snapshots", "oci-layout"), "the snapshots are an OCI Image Layout")
	})
}

func TestStorage_ANodeWhoseDiskSnapshotsAreOnAnotherFileSystemDoesNotStart(t *testing.T) {
	nstest.Run(t, func(t *testing.T) {
		cfg := firecrackerConfig(t)
		require.NoError(t, os.MkdirAll(cfg.StateDir, 0o700))
		// /dev/shm is a tmpfs, so a link out of the disk directory into it
		// fails with EXDEV, as it does between any two file systems.
		other, err := os.MkdirTemp("/dev/shm", "mica-disk-snapshots-")
		require.NoError(t, err, "this test needs a second file system, and /dev/shm is it")
		t.Cleanup(func() { _ = os.RemoveAll(other) })
		require.NotEqual(t, deviceOf(t, other), deviceOf(t, cfg.StateDir), "the snapshots must be on a different file system than the disks")
		link := filepath.Join(cfg.StateDir, "disk-snapshots")
		require.NoError(t, os.Symlink(other, link))

		_, err = app.New(cfg)
		require.Error(t, err)
		assert.ErrorContains(t, err, "is not on the file system of the disk directory")
		assert.ErrorContains(t, err, filepath.Join(cfg.StateDir, "disks"))
		entries, err := os.ReadDir(filepath.Join(cfg.StateDir, "disks"))
		require.NoError(t, err)
		assert.Empty(t, entries, "the probe leaves nothing in the disk directory")

		// The control: with the snapshots under the state directory the same
		// node starts.
		require.NoError(t, os.Remove(link))
		_, err = app.New(cfg)
		require.NoError(t, err)
	})
}

func deviceOf(t *testing.T, path string) uint64 {
	t.Helper()
	var st unix.Stat_t
	require.NoError(t, unix.Stat(path, &st))
	return uint64(st.Dev)
}

// occupy puts a regular file where the node would make the directory name.
func occupy(name string) func(t *testing.T, cfg *app.Config) func() {
	return func(t *testing.T, cfg *app.Config) func() {
		path := filepath.Join(cfg.StateDir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		return func() { require.NoError(t, os.Remove(path)) }
	}
}

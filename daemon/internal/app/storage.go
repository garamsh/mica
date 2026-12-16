package app

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/garamsh/mvmd/daemon/internal/diskfile"
	"github.com/garamsh/mvmd/daemon/internal/disksnapshotstore"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/snapshotstore"
)

// realStorage constructs the Disk and the Snapshot Store of a node that runs
// a real Driver: root disks in "disks", disk snapshots in "disk-snapshots"
// and snapshots, an OCI Image Layout, in "snapshots", all under the state
// directory (runtime.md §State and stability). Each input is checked here, so
// a node whose directories cannot be opened, or whose mkfs.ext4 fails the
// adapter's check, does not start.
func realStorage(cfg Config) (machine.Disk, machine.SnapshotStore, machine.DiskSnapshotStore, error) {
	// A root disk is owned by its Machine's VMM user and created by the
	// daemon, before the Machine's supervisor and its state directory exist,
	// so the disks share one directory that only the daemon can list.
	disks := filepath.Join(cfg.StateDir, "disks")
	if err := os.MkdirAll(disks, 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("the disk directory: %w", err)
	}
	disk, err := diskfile.NewDisk(disks, cfg.Disk.MKFS)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the Disk: %w", err)
	}
	snapshots, err := snapshotstore.New(filepath.Join(cfg.StateDir, "snapshots"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the Snapshot Store: %w", err)
	}
	diskSnapshots, err := disksnapshotstore.New(filepath.Join(cfg.StateDir, "disk-snapshots"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the Disk Snapshot Store: %w", err)
	}
	if err := checkDisksSameFileSystem(disks, filepath.Join(cfg.StateDir, "disk-snapshots", "staging")); err != nil {
		return nil, nil, nil, err
	}
	return disk, snapshots, diskSnapshots, nil
}

// checkDisksSameFileSystem probes that the disk directory and the disk snapshot
// staging directory share a file system, as a clone needs, by a hard link, which
// fails with EXDEV across any two.
func checkDisksSameFileSystem(disks, staging string) error {
	probe, err := os.CreateTemp(disks, "tmp-probe-")
	if err != nil {
		return fmt.Errorf("the disk directory %s: %w", disks, err)
	}
	from := probe.Name()
	_ = probe.Close()
	defer func() { _ = os.Remove(from) }()
	to := filepath.Join(staging, filepath.Base(from))
	if err := os.Link(from, to); err != nil {
		return fmt.Errorf("the disk snapshot directory %s is not on the file system of the disk directory %s, so a disk could not be cloned into a snapshot: %w", staging, disks, err)
	}
	if err := os.Remove(to); err != nil {
		return fmt.Errorf("the disk snapshot staging directory %s: %w", staging, err)
	}
	return nil
}

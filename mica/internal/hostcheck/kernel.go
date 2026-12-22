package hostcheck

// Kernel answers what the check asks the running kernel rather than reads from a file.
type Kernel interface {
	// LandlockABI is the Landlock ABI the kernel reports, 0 where it offers no Landlock, built
	// without it or not in the active LSM list.
	LandlockABI() (int, error)
	// FileSystem is the file system of dir, or of its nearest ancestor that exists.
	FileSystem(dir string) (FileSystem, error)
	// VerityEnables reports whether a file made in dir, a directory that exists, takes fs-verity.
	VerityEnables(dir string) (bool, error)
}

// FileSystem is the file system a directory is on.
type FileSystem struct {
	// Dir is the directory that was read: the one asked for, or its nearest ancestor that exists.
	Dir string
	// Type is ext4, f2fs, btrfs, xfs, or another name the kernel's magic number gives. ext2 and
	// ext3 share ext4's magic number and read as ext4.
	Type string
}

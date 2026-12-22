package machine

import (
	"context"
	"path/filepath"
	"strings"
)

// HostDirectoryTag is the tag the virtio-fs device of a host directory
// advertises, and the guest mounts it by (ADR 0110).
const HostDirectoryTag = "host"

// HostDirectory is the one directory of the node's host a Machine shares with
// its guest, read-write (ADR 0110). A Create is given Path and MountPath; the
// Machine holds Path as Resolve answered it and the owner's ids.
type HostDirectory struct {
	// Path is the directory on the host: what the client named at Create and
	// what the node resolved it to in the Machine's record.
	Path string
	// MountPath is where the guest mounts it.
	MountPath string
	// UID and GID are the owner of the directory when it was resolved, whose
	// ids every write of the guest lands as. They are zero before Resolve.
	UID uint32
	GID uint32
}

// ResolvedDirectory is what a node's host answers for a path it allows.
type ResolvedDirectory struct {
	// Path is the directory with every link followed.
	Path string
	// UID and GID are the directory's owner, neither of them root.
	UID uint32
	GID uint32
}

// HostDirectories is the node's host as far as a directory it shares goes: the
// root its configuration allows and the files below it. It answers in the
// outcome kinds of this package, so that a refusal reaches the caller as it
// is: ErrInvalid for a path outside what the node allows, ErrPreconditionFailed
// for a node that allows none (ADR 0110).
type HostDirectories interface {
	// Resolve follows every link of path and returns the directory it names,
	// which must lie strictly below the allowed root and be owned by a user other
	// than root.
	Resolve(ctx context.Context, path string) (ResolvedDirectory, error)
	// Virtiofsd is the host path of the virtiofsd the node's configuration names.
	Virtiofsd() string
	// Root is the resolved root the node allows directories below: the one place
	// whose files the supervisor opens a directory beneath, so that no link made
	// after Resolve leads out of it.
	Root() string
}

// WithHostDirectories gives the service the host it resolves a Machine's
// directory against. Without it a node allows none.
func WithHostDirectories(h HostDirectories) Option {
	return func(s *service) { s.hostDirs = h }
}

// checkHostDirectory refuses a directory the request cannot be valid with, before
// the host is asked: a path or mount path outside the forms the API states.
func (s Spec) checkHostDirectory() error {
	d := s.HostDirectory
	if d == nil {
		return nil
	}
	if s.OS != nil {
		return fail(ErrInvalid, "host_directory: an OS-form Machine has no guest agent to mount it")
	}
	if !filepath.IsAbs(d.Path) || filepath.Clean(d.Path) != d.Path || d.Path == "/" {
		return fail(ErrInvalid, "host_directory: the path %q is not an absolute, clean path other than /", d.Path)
	}
	if d.MountPath == "" {
		return fail(ErrInvalid, "host_directory: the mount path is empty")
	}
	if err := checkMountPath(d.MountPath); err != nil {
		return fail(ErrInvalid, "host_directory: %v", err)
	}
	for _, a := range s.Disks {
		if a.MountPath != "" && overlaps(a.MountPath, d.MountPath) {
			return fail(ErrInvalid, "host_directory: the mount path %q is, contains or lies inside the disk mount path %q", d.MountPath, a.MountPath)
		}
	}
	return nil
}

// overlaps reports whether either directory is the other or inside it.
func overlaps(a, b string) bool {
	inside := func(dir, p string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	return inside(a, b) || inside(b, a)
}

// resolveHostDirectory asks the node's host for the directory of the request
// and returns it as the Machine holds it. It answers ErrPreconditionFailed
// when the node allows none.
func (s *service) resolveHostDirectory(ctx context.Context, d HostDirectory) (HostDirectory, error) {
	if s.hostDirs == nil {
		return HostDirectory{}, fail(ErrPreconditionFailed, "the node allows no host directory")
	}
	r, err := s.hostDirs.Resolve(ctx, d.Path)
	if err != nil {
		return HostDirectory{}, err
	}
	d.Path, d.UID, d.GID = r.Path, r.UID, r.GID
	return d, nil
}

// refuseSharedDirectory is ErrConflict when another Machine holds a directory
// that is, contains or lies inside d, naming it. The caller holds hostDirMu,
// which serializes the check with the setting of the record.
func (s *service) refuseSharedDirectory(id MachineID, d HostDirectory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, rec := range s.records {
		if other == id || rec.Machine == nil || rec.Machine.HostDirectory == nil {
			continue
		}
		if overlaps(d.Path, rec.Machine.HostDirectory.Path) {
			return fail(ErrConflict, "host_directory: %s is held by Machine %q (%s)", d.Path, other, rec.Machine.HostDirectory.Path)
		}
	}
	return nil
}

// recheckHostDirectory resolves a Machine's directory again at a start: the
// directory must still lie where the node allows and be where it was, owned by
// whom it was (ADR 0110).
func (s *service) recheckHostDirectory(ctx context.Context, m Machine) error {
	if m.HostDirectory == nil {
		return nil
	}
	now, err := s.resolveHostDirectory(ctx, *m.HostDirectory)
	if err != nil {
		return err
	}
	if now != *m.HostDirectory {
		return fail(ErrPreconditionFailed, "the host directory %s of Machine %q is now %s, owned by %d:%d; it was owned by %d:%d", m.HostDirectory.Path, m.ID, now.Path, now.UID, now.GID, m.HostDirectory.UID, m.HostDirectory.GID)
	}
	return nil
}

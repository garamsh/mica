package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

func shared(path, mount string) machine.Spec {
	spec := baseSpec()
	spec.HostDirectory = &machine.HostDirectory{Path: path, MountPath: mount}
	return spec
}

func hostDirEnv(caps ...machine.Capability) (*env, *memory.HostDirectories) {
	h := memory.NewHostDirectories()
	h.Allow("/srv/share/a", machine.ResolvedDirectory{Path: "/srv/share/a", UID: 1001, GID: 1002})
	h.Allow("/srv/share/link", machine.ResolvedDirectory{Path: "/srv/share/a", UID: 1001, GID: 1002})
	h.Allow("/srv/share/a/inner", machine.ResolvedDirectory{Path: "/srv/share/a/inner", UID: 1001, GID: 1002})
	h.Allow("/srv/share/b", machine.ResolvedDirectory{Path: "/srv/share/b", UID: 1001, GID: 1002})
	return newEnvWith(caps, machine.WithHostDirectories(h)), h
}

// A Machine records the directory as resolved and boots with it: the VMM's
// description and the guest's boot both carry it, with the owner's ids (ADR 0110).
func TestCreate_HostDirectoryIsRecordedResolvedAndBooted(t *testing.T) {
	ctx := context.Background()
	e, _ := hostDirEnv(machine.CapabilityHostDirectory)
	require.NoError(t, e.svc.Create(ctx, "m", "r", shared("/srv/share/link", "/work")))
	got := e.requireState(t, "m", machine.StateCreated)
	assert.Equal(t, &machine.HostDirectory{Path: "/srv/share/a", MountPath: "/work", UID: 1001, GID: 1002}, got.HostDirectory)

	require.NoError(t, e.svc.Start(ctx, "m"))
	boot := e.driver.BootedWith("m")
	require.NotNil(t, boot.HostDirectory)
	assert.Equal(t, "/srv/share/a", boot.HostDirectory.Path)
	assert.Equal(t, "/usr/libexec/virtiofsd", boot.Virtiofsd)
	assert.Equal(t, "/srv/share", boot.HostDirectoryRoot)
	boots := e.guest.Boots("m")
	require.Len(t, boots, 1)
	require.NotNil(t, boots[0].HostDirectory)
	assert.Equal(t, "/work", boots[0].HostDirectory.MountPath)
}

func TestCreate_HostDirectoryRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("a node that allows none", func(t *testing.T) {
		e := newEnv(machine.CapabilityHostDirectory)
		err := e.svc.Create(ctx, "m", "r", shared("/srv/share/a", "/work"))
		assert.ErrorIs(t, err, machine.ErrPreconditionFailed)
	})
	t.Run("a Driver without the capability", func(t *testing.T) {
		e, _ := hostDirEnv()
		assert.ErrorIs(t, e.svc.Create(ctx, "m", "r", shared("/srv/share/a", "/work")), machine.ErrPreconditionFailed)
	})
	t.Run("a path the host does not allow", func(t *testing.T) {
		e, _ := hostDirEnv(machine.CapabilityHostDirectory)
		assert.ErrorIs(t, e.svc.Create(ctx, "m", "r", shared("/etc", "/work")), machine.ErrInvalid)
	})
	for name, spec := range map[string]machine.Spec{
		"a relative path":          shared("srv/share/a", "/work"),
		"dot dot":                  shared("/srv/share/a/../b", "/work"),
		"the root":                 shared("/", "/work"),
		"no mount path":            shared("/srv/share/a", ""),
		"a relative mount":         shared("/srv/share/a", "work"),
		"a reserved mount":         shared("/srv/share/a", "/proc/x"),
		"a mount of a disk":        withDisk(shared("/srv/share/a", "/data"), "/data"),
		"a mount inside a disk's":  withDisk(shared("/srv/share/a", "/data/work"), "/data"),
		"a mount holding a disk's": withDisk(shared("/srv/share/a", "/data"), "/data/sub"),
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := hostDirEnv(machine.CapabilityHostDirectory, machine.CapabilityDiskHotplug)
			e.disks.Provide("d1")
			assert.ErrorIs(t, e.svc.Create(ctx, "m", "r", spec), machine.ErrInvalid)
		})
	}
}

func withDisk(spec machine.Spec, mount string) machine.Spec {
	spec.Disks = []machine.DiskAttachment{{Disk: "d1", MountPath: mount}}
	return spec
}

// One directory, one Machine: the same directory, one inside it and one that
// holds it are each a conflict that names the holder (ADR 0110).
func TestCreate_HostDirectoryHasOneMachine(t *testing.T) {
	ctx := context.Background()
	e, _ := hostDirEnv(machine.CapabilityHostDirectory)
	require.NoError(t, e.svc.Create(ctx, "first", "r1", shared("/srv/share/a", "/work")))

	for _, path := range []string{"/srv/share/a", "/srv/share/link", "/srv/share/a/inner"} {
		err := e.svc.Create(ctx, "second", "r2-"+machine.RequestID(path), shared(path, "/work"))
		require.ErrorIs(t, err, machine.ErrConflict, path)
		assert.Contains(t, err.Error(), "first")
	}
	// Another directory is free, and a deleted Machine frees its own.
	require.NoError(t, e.svc.Create(ctx, "other", "r3", shared("/srv/share/b", "/work")))
	require.NoError(t, e.svc.Delete(ctx, "first"))
	require.NoError(t, e.svc.Create(ctx, "second", "r4", shared("/srv/share/a", "/work")))
}

// A start resolves the directory again: one that moved or changed owner since
// Create is refused, and nothing boots.
func TestStart_HostDirectoryThatChangedIsRefused(t *testing.T) {
	ctx := context.Background()
	e, h := hostDirEnv(machine.CapabilityHostDirectory)
	require.NoError(t, e.svc.Create(ctx, "m", "r", shared("/srv/share/a", "/work")))

	h.Allow("/srv/share/a", machine.ResolvedDirectory{Path: "/srv/share/elsewhere", UID: 1001, GID: 1002})
	assert.ErrorIs(t, e.svc.Start(ctx, "m"), machine.ErrPreconditionFailed)
	h.Allow("/srv/share/a", machine.ResolvedDirectory{Path: "/srv/share/a", UID: 0, GID: 0})
	assert.ErrorIs(t, e.svc.Start(ctx, "m"), machine.ErrPreconditionFailed)
	e.requireState(t, "m", machine.StateCreated)

	h.Allow("/srv/share/a", machine.ResolvedDirectory{Path: "/srv/share/a", UID: 1001, GID: 1002})
	require.NoError(t, e.svc.Start(ctx, "m"))
}

func TestSnapshot_HostDirectoryMachineIsRefused(t *testing.T) {
	ctx := context.Background()
	e, _ := hostDirEnv(machine.CapabilityHostDirectory, machine.CapabilitySnapshot)
	require.NoError(t, e.svc.Create(ctx, "m", "r", shared("/srv/share/a", "/work")))
	require.NoError(t, e.svc.Start(ctx, "m"))
	assert.ErrorIs(t, e.svc.Snapshot(ctx, "m", "s", "rs"), machine.ErrPreconditionFailed)
}

func TestCreate_OSFormRefusesHostDirectory(t *testing.T) {
	spec := shared("/srv/share/a", "/work")
	spec.OS = &machine.OSBoot{BootSet: "x"}
	e, _ := hostDirEnv(machine.CapabilityHostDirectory)
	assert.ErrorIs(t, e.svc.Create(context.Background(), "m", "r", spec), machine.ErrInvalid)
}

// A disk attached later is refused a mount path that overlaps the directory's.
func TestAttachDisk_RefusesAMountPathThatOverlapsTheHostDirectory(t *testing.T) {
	ctx := context.Background()
	e, _ := hostDirEnv(machine.CapabilityHostDirectory, machine.CapabilityDiskHotplug)
	e.disks.Provide("d1")
	require.NoError(t, e.svc.Create(ctx, "m", "r", shared("/srv/share/a", "/work")))
	for _, path := range []string{"/work", "/work/sub", "/"} {
		err := e.svc.AttachDisk(ctx, "m", machine.DiskAttachment{Disk: "d1", MountPath: path})
		assert.Error(t, err, path)
	}
	assert.ErrorIs(t, e.svc.AttachDisk(ctx, "m", machine.DiskAttachment{Disk: "d1", MountPath: "/work/sub"}), machine.ErrInvalid)
	assert.NoError(t, e.svc.AttachDisk(ctx, "m", machine.DiskAttachment{Disk: "d1", MountPath: "/data"}))
}

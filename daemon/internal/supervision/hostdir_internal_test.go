package supervision

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

func TestToHostDirectory(t *testing.T) {
	assert.Nil(t, toHostDirectory(machine.ProcessDescription{}, "/run/m"))
	got := toHostDirectory(machine.ProcessDescription{
		Virtiofsd:         "/usr/lib/virtiofsd",
		HostDirectoryRoot: "/srv",
		HostDirectory:     &machine.HostDirectory{Path: "/srv/a", MountPath: "/work", UID: 1001, GID: 1002},
	}, "/run/m")
	assert.Equal(t, "/usr/lib/virtiofsd", got.GetVirtiofsd())
	assert.Equal(t, "/srv", got.GetRoot())
	assert.Equal(t, "/srv/a", got.GetPath())
	assert.Equal(t, uint32(1001), got.GetUid())
	assert.Equal(t, uint32(1002), got.GetGid())
	assert.Equal(t, "/run/m/virtiofsd.sock", got.GetSocket())
}

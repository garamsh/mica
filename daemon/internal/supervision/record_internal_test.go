package supervision

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/statedir"
)

// A snapshot reads the limits over the VMM from the record of its cgroup
// (package snapshotroom), whether or not the Machine names a cgroup.
func TestPlaceCgroups_RecordsTheVMMsCgroup(t *testing.T) {
	for name, cgroup := range map[string]string{"no cgroup of its own": "", "a cgroup of its own": "/pod/container"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "pod"), 0o755))
			a := &Adapter{cfg: Config{CgroupRoot: root, VMMCgroup: filepath.Join(root, "mica-vmm")}}
			state := t.TempDir()

			p, err := a.placeCgroups("m1", state, cgroup, false)
			require.NoError(t, err)

			recorded, err := os.ReadFile(statedir.VMMCgroup(state))
			require.NoError(t, err)
			assert.Equal(t, p.vmm, string(recorded))
		})
	}
}

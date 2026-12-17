package supervision

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/statedir"
)

// The systemd form places the Machine's cgroup as the scope under its slice's
// path below the root, and records it in the state directory.
func TestPlaceCgroups_TheSystemdFormIsTheScopeUnderItsSlice(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	slice := filepath.Join(root, "kubepods.slice", "kubepods-pod1.slice")
	require.NoError(t, os.MkdirAll(slice, 0o755))
	a := &Adapter{cfg: Config{Dir: t.TempDir(), CgroupRoot: root, VMMCgroup: filepath.Join(root, "mvmd-vmm")}}

	p, err := a.placeCgroups("m1", state, "kubepods-pod1.slice:cri-containerd:c1")
	require.NoError(t, err)
	scope := filepath.Join(slice, "cri-containerd-c1.scope")
	assert.Equal(t, cgroupPlacement{supervisor: filepath.Join(scope, "supervisor"), vmm: filepath.Join(scope, "vmm")}, p)
	assert.DirExists(t, p.supervisor)
	assert.DirExists(t, p.vmm)
	recorded, err := os.ReadFile(statedir.Cgroup(state))
	require.NoError(t, err)
	assert.Equal(t, scope, string(recorded))

	_, err = a.placeCgroups("m2", t.TempDir(), "kubepods-pod2.slice:cri-containerd:c2")
	require.ErrorContains(t, err, "is not a cgroup on this host")
}

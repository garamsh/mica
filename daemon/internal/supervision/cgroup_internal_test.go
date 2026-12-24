package supervision

import (
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// The systemd form places the Machine's cgroup as the scope under its slice's
// path below the root, and records it in the state directory.
func TestPlaceCgroups_TheSystemdFormIsTheScopeUnderItsSlice(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	slice := filepath.Join(root, "kubepods.slice", "kubepods-pod1.slice")
	require.NoError(t, os.MkdirAll(slice, 0o755))
	a := &Adapter{cfg: Config{Dir: t.TempDir(), CgroupRoot: root, VMMCgroup: filepath.Join(root, "mica-vmm")}}

	p, err := a.placeCgroups("m1", state, "kubepods-pod1.slice:cri-containerd:c1", true)
	require.NoError(t, err)
	scope := filepath.Join(slice, "cri-containerd-c1.scope")
	assert.Equal(t, cgroupPlacement{supervisor: filepath.Join(scope, "supervisor"), vmm: filepath.Join(scope, "vmm"), pageServer: filepath.Join(root, "mica-vmm-pages", "m1")}, p)
	assert.DirExists(t, p.pageServer)
	assert.DirExists(t, p.supervisor)
	assert.DirExists(t, p.vmm)
	recorded, err := os.ReadFile(statedir.Cgroup(state))
	require.NoError(t, err)
	assert.Equal(t, scope, string(recorded))

	_, err = a.placeCgroups("m2", t.TempDir(), "kubepods-pod2.slice:cri-containerd:c2", false)
	require.ErrorContains(t, err, "is not a cgroup on this host")
}

// RemoveState removes the Machine's own cgroup before its state directory,
// and one that stays keeps the directory and the record that names it; the
// control is the removal once the cgroup can go.
func TestRemoveState_KeepsTheDirectoryWhileTheMachinesCgroupStays(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	a := &Adapter{cfg: Config{Dir: dir, CgroupRoot: root, VMMCgroup: filepath.Join(root, "mica-vmm")}}
	state := filepath.Join(dir, "m1")
	require.NoError(t, os.MkdirAll(state, 0o755))
	scope := filepath.Join(root, "kubepods.slice", "kubepods-pod1.slice", "cri-containerd-c1.scope")
	vmm := filepath.Join(scope, machineVMMCgroup)
	require.NoError(t, os.MkdirAll(vmm, 0o755))
	// A file in the VMM's cgroup stands for the process the kernel still holds
	// there: the cgroup cannot be removed.
	held := filepath.Join(vmm, "held")
	require.NoError(t, os.WriteFile(held, nil, 0o600))
	require.NoError(t, os.WriteFile(statedir.Cgroup(state), []byte(scope), 0o600))

	err := a.RemoveState(t.Context(), "m1")
	require.ErrorIs(t, err, machine.ErrNotAttempted)
	assert.ErrorContains(t, err, vmm)
	assert.FileExists(t, statedir.Cgroup(state), "the record of the cgroup stays")

	require.NoError(t, os.Remove(held))
	require.NoError(t, a.RemoveState(t.Context(), "m1"))
	assert.NoDirExists(t, scope, "the Machine's cgroup goes")
	assert.NoDirExists(t, state)
}

// tail cuts at a character: a cut that falls inside one starts after it.
func TestTail_StartsAtACharacter(t *testing.T) {
	got := tail([]byte("가나다"), 4)
	assert.True(t, utf8.ValidString(got), "%q", got)
	assert.Equal(t, "다", got)
	assert.Equal(t, "나다", tail([]byte("가나다"), 6), "control: a cut between characters keeps them")
}

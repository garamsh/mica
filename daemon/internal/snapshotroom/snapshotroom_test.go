package snapshotroom_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/snapshotroom"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// group writes a cgroup's memory files, in MiB.
func group(t *testing.T, dir, limit string, current, file, shmem int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.max"), []byte(limit+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.current"), fmt.Appendf(nil, "%d\n", current<<20), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.stat"), fmt.Appendf(nil, "anon 0\nfile %d\nshmem %d\n", file<<20, shmem<<20), 0o600))
}

func TestCheck(t *testing.T) {
	const limit = "402653184" // 384 MiB
	for name, c := range map[string]struct {
		pod                  string
		current, file, shmem int
		refused              bool
	}{
		"a limit filled by page cache has room":  {limit, 384, 200, 0, false},
		"a limit filled by the guest has none":   {limit, 360, 0, 0, true},
		"shared memory is not reclaimable cache": {limit, 384, 200, 190, true},
		"no limit on the Pod":                    {"max", 4000, 0, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			pod := filepath.Join(root, "pod")
			own := filepath.Join(pod, "container")
			group(t, filepath.Join(own, "vmm"), "max", 1, 0, 0)
			group(t, own, "max", 1, 0, 0)
			group(t, pod, c.pod, c.current, c.file, c.shmem)
			state := t.TempDir()
			require.NoError(t, os.WriteFile(statedir.Cgroup(state), []byte(own), 0o600))

			err := snapshotroom.Check(statedir.Run(state), 0, 0)

			if c.refused {
				assert.ErrorContains(t, err, "on cgroup "+pod+" leaves")
				assert.ErrorContains(t, err, "give the Pod more memory")
				assert.ErrorIs(t, err, machine.ErrPreconditionFailed)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheck_AMachineWithNoRecordedCgroupIsNotChecked(t *testing.T) {
	assert.NoError(t, snapshotroom.Check(statedir.Run(t.TempDir()), 0, 0))
}

// A limit that is not the Pod's own, such as a QoS slice's or the node's, is
// named, and more memory for the Pod is not the advice.
func TestCheck_ALimitAboveThePodIsNamedWithoutAdvisingThePod(t *testing.T) {
	root := t.TempDir()
	slice := filepath.Join(root, "kubepods")
	own := filepath.Join(slice, "pod1", "container")
	group(t, filepath.Join(own, "vmm"), "max", 1, 0, 0)
	group(t, own, "max", 1, 0, 0)
	group(t, filepath.Join(slice, "pod1"), "max", 1, 0, 0)
	group(t, slice, "402653184", 380, 0, 0)
	state := t.TempDir()
	require.NoError(t, os.WriteFile(statedir.Cgroup(state), []byte(own), 0o600))

	err := snapshotroom.Check(statedir.Run(state), 0, 0)

	assert.ErrorContains(t, err, "on cgroup "+slice+" leaves 4 MiB")
	assert.NotContains(t, err.Error(), "give the Pod more memory")
}

// A Machine that names no cgroup has its VMM in one of the node's, which is
// checked too.
func TestCheck_TheVMMCgroupOfAMachineThatNamesNoneIsChecked(t *testing.T) {
	vmm := filepath.Join(t.TempDir(), "mica-vmm", "m1")
	group(t, vmm, "402653184", 380, 0, 0)
	state := t.TempDir()
	require.NoError(t, os.WriteFile(statedir.VMMCgroup(state), []byte(vmm), 0o600))

	assert.ErrorContains(t, snapshotroom.Check(statedir.Run(state), 0, 0), "on cgroup "+vmm)
}

// lazyUnder is the run directory of a lazily restored VMM holding 100 MiB of
// guest memory, under a slice with 1 GiB free.
func lazyUnder(t *testing.T) string {
	t.Helper()
	slice := filepath.Join(t.TempDir(), "kubepods")
	vmm := filepath.Join(slice, "pod1", "container", "vmm")
	group(t, vmm, "max", 100, 0, 0)
	require.NoError(t, os.WriteFile(filepath.Join(vmm, "memory.stat"), fmt.Appendf(nil, "anon %d\nfile 0\n", 100<<20), 0o600))
	group(t, filepath.Dir(vmm), "max", 100, 0, 0)
	group(t, filepath.Join(slice, "pod1"), "max", 100, 0, 0)
	group(t, slice, "8589934592", 7168, 0, 0)
	state := t.TempDir()
	require.NoError(t, os.WriteFile(statedir.VMMCgroup(state), []byte(vmm), 0o600))
	return statedir.Run(state)
}

// The write of a lazily restored guest faults in only what the snapshot
// stores: the rest is the kernel's zero page, which charges nothing.
func TestCheck_AnIdleLazilyRestoredGuestNeedsOnlyWhatItsSnapshotStores(t *testing.T) {
	assert.NoError(t, snapshotroom.Check(lazyUnder(t), 4<<30, 200<<20))
}

func TestCheck_AFullLazilyRestoredGuestIsRefused(t *testing.T) {
	err := snapshotroom.Check(lazyUnder(t), 4<<30, 4<<30)

	assert.ErrorContains(t, err, "3996 of it guest memory the write may still read")
}

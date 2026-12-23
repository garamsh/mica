package snapshotroom_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

			err := snapshotroom.Check(statedir.Run(state))

			if c.refused {
				assert.ErrorContains(t, err, "give the Pod more memory")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheck_AMachineWithNoRecordedCgroupIsNotChecked(t *testing.T) {
	assert.NoError(t, snapshotroom.Check(statedir.Run(t.TempDir())))
}

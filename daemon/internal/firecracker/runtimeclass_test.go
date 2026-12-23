package firecracker_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/drivertest"
)

// The mica-light RuntimeClass's overhead covers the most the Driver adds to
// its VMM's cgroup beside the guest, so the Pod's cgroup above it does not cut
// the VMM short, and the memory of a lazy restore's page server too, which is in
// no Pod's cgroup and which nothing else has the scheduler count (ADR 0226).
func TestOverhead_FitsTheMicaLightRuntimeClass(t *testing.T) {
	n := newNode(t)
	booted, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)
	lazy := lazyNode(t)
	files, _ := indexedFiles(t)
	restored, err := lazy.driver.DescribeRestore(context.Background(), "m2", lazy.restoreSpec("tap-m2"), files)
	require.NoError(t, err)
	require.NotNil(t, restored.PageServer, "the restore is the lazy one")
	// Its limit has room for the guest's page tables beside, 1/512 of the guest's
	// memory, which no fixed overhead can hold.
	pageServer := restored.PageServer.Limits.MemoryBytes - lazy.restoreSpec("tap-m2").Resources.MemoryBytes/512

	memory, cpus := drivertest.RuntimeClassOverhead(t, "mica-light")
	for name, o := range map[string]struct {
		memory uint64
		cpus   float64
	}{
		"a boot":         {booted.Overhead.MemoryBytes, booted.Overhead.CPUs},
		"a lazy restore": {restored.Overhead.MemoryBytes + pageServer, restored.Overhead.CPUs},
	} {
		assert.LessOrEqual(t, o.memory, memory, "%s: the VMM's memory overhead is above the RuntimeClass's", name)
		assert.LessOrEqual(t, o.cpus, cpus, "%s: the VMM's CPU overhead is above the RuntimeClass's", name)
	}
}

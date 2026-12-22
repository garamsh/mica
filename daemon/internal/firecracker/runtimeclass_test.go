package firecracker_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/drivertest"
)

// The mica-light RuntimeClass's overhead covers the most the Driver adds to
// its VMM's cgroup beside the guest, a boot's and a lazy restore's with its
// page server, so the Pod's cgroup above it does not cut the VMM short.
func TestOverhead_FitsTheMicaLightRuntimeClass(t *testing.T) {
	n := newNode(t)
	booted, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)
	lazy := lazyNode(t)
	files, _ := indexedFiles(t)
	restored, err := lazy.driver.DescribeRestore(context.Background(), "m2", lazy.restoreSpec("tap-m2"), files)
	require.NoError(t, err)
	require.NotNil(t, restored.PageServer, "the restore is the lazy one, with the page server in the cgroup")

	memory, cpus := drivertest.RuntimeClassOverhead(t, "mica-light")
	for name, o := range map[string]struct {
		memory uint64
		cpus   float64
	}{
		"a boot":         {booted.Overhead.MemoryBytes, booted.Overhead.CPUs},
		"a lazy restore": {restored.Overhead.MemoryBytes, restored.Overhead.CPUs},
	} {
		assert.LessOrEqual(t, o.memory, memory, "%s: the VMM's memory overhead is above the RuntimeClass's", name)
		assert.LessOrEqual(t, o.cpus, cpus, "%s: the VMM's CPU overhead is above the RuntimeClass's", name)
	}
}

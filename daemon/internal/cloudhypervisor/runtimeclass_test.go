package cloudhypervisor_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/drivertest"
)

// The mvmd-computer RuntimeClass's overhead covers what the Driver adds to its
// VMM's cgroup beside the guest, so the Pod's cgroup above it does not cut the
// VMM short. A restore adds nothing to a boot's.
func TestOverhead_FitsTheMvmdComputerRuntimeClass(t *testing.T) {
	n := newNode(t)
	p, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)

	memory, cpus := drivertest.RuntimeClassOverhead(t, "mvmd-computer")
	assert.LessOrEqual(t, p.Overhead.MemoryBytes, memory, "the VMM's memory overhead is above the RuntimeClass's")
	assert.LessOrEqual(t, p.Overhead.CPUs, cpus, "the VMM's CPU overhead is above the RuntimeClass's")
}

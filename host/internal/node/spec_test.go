package node

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpecLimits reads a VM's vCPUs and memory from the linux.resources
// containerd v2.2.6 writes for a container's requests and limits
// (internal/cri/opts WithResources), which leaves out a field whose value is
// zero: a limit the spec does not state is zero.
func TestSpecLimits(t *testing.T) {
	tests := []struct {
		name         string
		linux        string
		cpus         uint32
		memoryBytes  uint64
		refusedMatch string
	}{
		{name: "requests and limits of cpu 1 and memory 1Gi", linux: kubeletResources, cpus: 1, memoryBytes: 1 << 30},
		{name: "a CPU limit of 500m is one vCPU", linux: `{"resources":{"memory":{"limit":536870912},"cpu":{"shares":512,"quota":50000,"period":100000}}}`, cpus: 1, memoryBytes: 512 << 20},
		{name: "a CPU limit of 1500m is two vCPUs", linux: `{"resources":{"memory":{"limit":1073741824},"cpu":{"shares":1536,"quota":150000,"period":100000}}}`, cpus: 2, memoryBytes: 1 << 30},
		{name: "a CPU request without a limit states no vCPUs", linux: `{"resources":{"memory":{"limit":1073741824},"cpu":{"shares":2048,"period":100000}}}`, cpus: 0, memoryBytes: 1 << 30},
		{name: "a memory limit of 1G is rounded down to 2 MiB", linux: `{"resources":{"memory":{"limit":1000000000},"cpu":{"shares":1024,"quota":100000,"period":100000}}}`, cpus: 1, memoryBytes: 1000000000 / (2 << 20) * (2 << 20)},
		{name: "no memory limit states no memory", linux: `{"resources":{"cpu":{"shares":1024,"quota":100000,"period":100000}}}`, cpus: 1, memoryBytes: 0},
		{name: "no linux object states neither", linux: `null`},
		{name: "a memory limit under 2 MiB is refused", linux: `{"resources":{"memory":{"limit":1048576}}}`, refusedMatch: "less than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := parseSpec([]byte(`{"linux":` + tt.linux + `}`))
			require.NoError(t, err)
			cpus, memory, err := spec.limits()
			if tt.refusedMatch != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.refusedMatch)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.cpus, cpus)
			assert.Equal(t, tt.memoryBytes, memory)
		})
	}
}

package supervision

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/daemon/internal/machine"
	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

func TestToPageServer(t *testing.T) {
	assert.Nil(t, toPageServer(machine.ProcessDescription{}, "/run/m", ""))
	got := toPageServer(machine.ProcessDescription{PageServer: &machine.PageServer{Index: "/s/memory.chunks", Chunks: []string{"/s/blobs/ab"}, Limits: machine.ProcessOverhead{MemoryBytes: 64, Tasks: 16, CPUs: 1}}}, "/run/m", "/cg/pages/m")
	assert.True(t, proto.Equal(&pb.PageServer{Index: "/s/memory.chunks", Chunks: []string{"/s/blobs/ab"}, Socket: "/run/m/memory.sock",
		Cgroup: "/cg/pages/m", MemoryBytes: 64, Tasks: 16, Cpus: 1}, got), "got %v", got)
}

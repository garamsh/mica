package supervision

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/daemon/internal/machine"
	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

func TestToPageServer(t *testing.T) {
	assert.Nil(t, toPageServer(machine.ProcessDescription{}, "/run/m"))
	got := toPageServer(machine.ProcessDescription{PageServer: &machine.PageServer{Index: "/s/memory.chunks", Chunks: []string{"/s/blobs/ab"}}}, "/run/m")
	assert.True(t, proto.Equal(&pb.PageServer{Index: "/s/memory.chunks", Chunks: []string{"/s/blobs/ab"}, Socket: "/run/m/memory.sock"}, got), "got %v", got)
}

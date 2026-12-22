package node

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/release"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// vmmRuntime is a handler's mvmd that answers its Driver alone, or fails while
// down.
type vmmRuntime struct {
	v1alpha2.RuntimeServiceClient
	name, version string
	down          bool
}

func (r *vmmRuntime) GetRuntimeInfo(context.Context, *v1alpha2.GetRuntimeInfoRequest, ...grpc.CallOption) (*v1alpha2.GetRuntimeInfoResponse, error) {
	if r.down {
		return nil, status.Error(codes.Unavailable, "down")
	}
	return &v1alpha2.GetRuntimeInfoResponse{Drivers: []*v1alpha2.DriverInfo{{Driver: &v1alpha2.Driver{Name: r.name, Version: r.version}}}}, nil
}

type fakeAnnotations struct {
	values []string
	err    error
}

func (f *fakeAnnotations) SetNodeAnnotation(_ context.Context, node, key, value string) error {
	if f.err != nil {
		return f.err
	}
	f.values = append(f.values, node+" "+key+" "+value)
	return nil
}

func TestVMMReporter_WritesEachHandlersVMMAtEveryPass(t *testing.T) {
	light, computer := &vmmRuntime{name: "firecracker", version: "1.17.0"}, &vmmRuntime{name: "cloud-hypervisor", version: "54.0", down: true}
	nodes := &fakeAnnotations{err: status.Error(codes.Unavailable, "no API server")}
	r := NewVMMReporter("v0.2.0", Runtimes{"mvmd-light": light, "mvmd-computer": computer}, nodes, "node-1", 0, testLog())
	wrote := func(i int) release.NodeVMMs {
		t.Helper()
		require.Len(t, nodes.values, i+1)
		prefix := "node-1 mvmd.garam.sh/vmms "
		require.Contains(t, nodes.values[i], prefix)
		v, err := release.ParseNodeVMMs(nodes.values[i][len(prefix):])
		require.NoError(t, err)
		return v
	}

	r.pass(t.Context())
	assert.Empty(t, nodes.values)
	nodes.err = nil
	r.pass(t.Context())
	assert.Equal(t, release.NodeVMMs{Release: "v0.2.0", Handlers: map[string]release.VMM{"mvmd-light": {Name: "firecracker", Version: "1.17.0"}}}, wrote(0), "a write that failed is tried again, and a handler that has not answered is absent")

	computer.down = false
	r.pass(t.Context())
	assert.Equal(t, release.VMM{Name: "cloud-hypervisor", Version: "54.0"}, wrote(1).Handlers["mvmd-computer"])

	computer.down = true
	r.pass(t.Context())
	assert.Equal(t, "54.0", wrote(2).Handlers["mvmd-computer"].Version, "a handler that stops answering keeps its VMM, which is written again in case the Node lost it")

	computer.down, computer.version = false, "55.0"
	r.pass(t.Context())
	assert.Equal(t, "55.0", wrote(3).Handlers["mvmd-computer"].Version, "an mvmd replaced under the node agent is read again")
}

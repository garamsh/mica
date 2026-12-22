package node

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// vmmRuntime is a handler's micad that answers its Driver alone, or fails while
// down and answers nothing until its caller gives up where it hangs.
type vmmRuntime struct {
	v1alpha2.RuntimeServiceClient
	name, version string
	down, hangs   bool
	// It is down for downFor from since on.
	since   time.Time
	downFor time.Duration
}

func (r *vmmRuntime) GetRuntimeInfo(ctx context.Context, _ *v1alpha2.GetRuntimeInfoRequest, _ ...grpc.CallOption) (*v1alpha2.GetRuntimeInfoResponse, error) {
	if r.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if r.down || time.Since(r.since) < r.downFor {
		return nil, status.Error(codes.Unavailable, "down")
	}
	return &v1alpha2.GetRuntimeInfoResponse{Drivers: []*v1alpha2.DriverInfo{{Driver: &v1alpha2.Driver{Name: r.name, Version: r.version}}}}, nil
}

type fakeAnnotations struct {
	// at is when the first of values was set.
	at     time.Time
	values []string
	err    error
}

func (f *fakeAnnotations) SetNodeAnnotation(_ context.Context, node, key, value string) error {
	if f.err != nil {
		return f.err
	}
	if len(f.values) == 0 {
		f.at = time.Now()
	}
	f.values = append(f.values, node+" "+key+" "+value)
	return nil
}

// writes reads the VMMs written on node-1 so far.
func writes(t *testing.T, nodes *fakeAnnotations) []release.NodeVMMs {
	t.Helper()
	var out []release.NodeVMMs
	for _, value := range nodes.values {
		written, ok := strings.CutPrefix(value, "node-1 mica.garam.sh/vmms ")
		require.True(t, ok, value)
		v, err := release.ParseNodeVMMs(written)
		require.NoError(t, err)
		out = append(out, v)
	}
	return out
}

func TestVMMReporter_WritesEachHandlersVMMAtEveryPass(t *testing.T) {
	computer := &vmmRuntime{name: "cloud-hypervisor", version: "54.0"}
	nodes := &fakeAnnotations{err: status.Error(codes.Unavailable, "no API server")}
	r := NewVMMReporter("v0.2.0", Runtimes{"mica-computer": computer}, nodes, "node-1", 0, testLog())
	last := func() release.VMM {
		written := writes(t, nodes)
		return written[len(written)-1].Handlers["mica-computer"]
	}

	assert.False(t, r.pass(t.Context(), false), "a write that failed is tried again")
	assert.Empty(t, nodes.values)
	nodes.err = nil
	assert.True(t, r.pass(t.Context(), false))
	assert.Equal(t, []release.NodeVMMs{{Release: "v0.2.0", Handlers: map[string]release.VMM{"mica-computer": {Name: "cloud-hypervisor", Version: "54.0"}}}}, writes(t, nodes))

	computer.down = true
	assert.True(t, r.pass(t.Context(), false))
	require.Len(t, nodes.values, 2)
	assert.Equal(t, "54.0", last().Version, "a handler that stops answering keeps its VMM, which is written again in case the Node lost it")

	computer.down, computer.version = false, "55.0"
	assert.True(t, r.pass(t.Context(), false))
	assert.Equal(t, "55.0", last().Version, "a micad replaced under the node agent is read again")
}

// What the Node carries stands until every handler has answered, which is
// asked for every few seconds, and a handler that never answers, or hangs,
// holds the others back for about a minute alone.
func TestVMMReporter_WaitsForEveryHandlerButNotForEver(t *testing.T) {
	light, computer := release.VMM{Name: "firecracker", Version: "1.17.0"}, release.VMM{Name: "cloud-hypervisor", Version: "54.0"}
	for _, c := range []struct {
		name string
		// second is the handler that is not there from the start.
		second vmmRuntime
		// at is when the VMMs are first written.
		at   time.Duration
		want release.VMM
	}{
		{"answers late", vmmRuntime{downFor: 12 * time.Second}, 15 * time.Second, computer},
		{"never answers", vmmRuntime{down: true}, time.Minute, release.VMM{}},
		{"hangs", vmmRuntime{hangs: true}, 65 * time.Second, release.VMM{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				second := c.second
				second.name, second.version, second.since = computer.Name, computer.Version, time.Now()
				nodes := &fakeAnnotations{}
				r := NewVMMReporter("v0.2.0", Runtimes{"mica-light": &vmmRuntime{name: light.Name, version: light.Version}, "mica-computer": &second}, nodes, "node-1", 0, testLog())
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				start := time.Now()
				r.Run(ctx)
				assert.Equal(t, []release.NodeVMMs{{Release: "v0.2.0", Handlers: map[string]release.VMM{"mica-light": light, "mica-computer": c.want}}}, writes(t, nodes), "once: the next is an interval later")
				assert.Equal(t, c.at, nodes.at.Sub(start))
			})
		})
	}
}

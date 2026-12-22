package supervisor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

var (
	chunkA = "/var/lib/mica/snapshots/blobs/sha256/" + strings.Repeat("a", 64)
	chunkB = "/var/lib/mica/snapshots/blobs/sha256/" + strings.Repeat("b", 64)
)

func pageServerStart() *pb.StartRequest {
	return &pb.StartRequest{
		Uid: 1001, Gid: 1001,
		RunDir: "/var/lib/mica/run/m", RunDirInPath: "/run", Cgroup: "/sys/fs/cgroup/mica/m",
		PageServer: &pb.PageServer{
			Index:  "/var/lib/mica/snapshots/unpacked/x/state/snapshot.mem.chunks",
			Chunks: []string{chunkA, chunkB},
			Socket: "/var/lib/mica/run/m/memory.sock",
		},
	}
}

func TestCheckPageServer(t *testing.T) {
	require.NoError(t, checkPageServer(pageServerStart()))
	require.NoError(t, checkPageServer(&pb.StartRequest{}), "a start with no page server")
	for name, change := range map[string]func(*pb.StartRequest){
		"a relative index":           func(r *pb.StartRequest) { r.PageServer.Index = "x/memory.chunks" },
		"an unclean chunk":           func(r *pb.StartRequest) { r.PageServer.Chunks[0] = "/blobs/../" + strings.Repeat("a", 64) },
		"a chunk not named by sha":   func(r *pb.StartRequest) { r.PageServer.Chunks[0] = "/blobs/memory" },
		"an upper-case digest":       func(r *pb.StartRequest) { r.PageServer.Chunks[0] = "/blobs/" + strings.Repeat("A", 64) },
		"a chunk given twice":        func(r *pb.StartRequest) { r.PageServer.Chunks[1] = "/other/" + strings.Repeat("a", 64) },
		"a socket outside":           func(r *pb.StartRequest) { r.PageServer.Socket = "/tmp/memory.sock" },
		"a socket below the run dir": func(r *pb.StartRequest) { r.PageServer.Socket = "/var/lib/mica/run/m/d/memory.sock" },
	} {
		req := pageServerStart()
		change(req)
		assert.Error(t, checkPageServer(req), name)
	}
}

// The page server holds only the index and the chunks, read-only, under the
// names it reads them by, runs as the Machine's user in its cgroup, and gets
// no device node and no tap, so a network namespace of its own.
func TestPageServerRequest(t *testing.T) {
	req := pageServerStart()
	got := pageServerRequest("/usr/bin/micad-supervisor", req)
	want := &pb.StartRequest{
		Process: &pb.Process{
			Executable: "/usr/bin/micad-supervisor",
			Args:       []string{"serve-memory", "/snapshot/memory.chunks", "/snapshot/chunks", "/run/memory.sock"},
			BootFiles: []*pb.BlockDevice{
				{Path: req.PageServer.Index, InPath: "/snapshot/memory.chunks", ReadOnly: true},
				{Path: chunkA, InPath: "/snapshot/chunks/" + strings.Repeat("a", 64), ReadOnly: true},
				{Path: chunkB, InPath: "/snapshot/chunks/" + strings.Repeat("b", 64), ReadOnly: true},
			},
		},
		Uid: 1001, Gid: 1001,
		RunDir: req.RunDir, RunDirInPath: "/run", Cgroup: req.Cgroup,
	}
	assert.True(t, proto.Equal(want, got), "got %v", got)
	assert.True(t, newNetworkNamespace(got))
	require.NoError(t, checkRequest(got), "the confinement takes the description")
}

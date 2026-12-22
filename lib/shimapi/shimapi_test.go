package shimapi_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/shimapi"
	"github.com/garamsh/mica/lib/shimapi/shimapifake"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

func dialContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDial_RoundTrip(t *testing.T) {
	conn, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, shimapifake.New()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	info, err := v1alpha1.NewShimServiceClient(conn).Info(t.Context(), &v1alpha1.InfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{shimapi.Version}, info.GetApiVersions())
}

func TestDial_RefusesNodeAgentWithoutVersion(t *testing.T) {
	_, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, shimapifake.NewServing("v1alpha2")))
	require.ErrorIs(t, err, shimapi.ErrVersionNotServed)
}

func TestDial_RefusesMissingSocket(t *testing.T) {
	_, err := shimapi.Dial(dialContext(t), t.TempDir()+"/absent.sock")
	require.Error(t, err)
}

// countingServer counts the creates that reach it.
type countingServer struct {
	*shimapifake.Fake
	creates atomic.Int32
}

func (s *countingServer) Create(ctx context.Context, req *v1alpha1.CreateRequest) (*v1alpha1.CreateResponse, error) {
	s.creates.Add(1)
	return s.Fake.Create(ctx, req)
}

func TestDial_RefusesInvalidRequestBeforeSending(t *testing.T) {
	// A Unix socket path is at most 107 bytes, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "shimapi")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "shim.sock")
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := &countingServer{Fake: shimapifake.New()}
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, server)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := shimapi.Dial(dialContext(t), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = v1alpha1.NewShimServiceClient(conn).Create(t.Context(), &v1alpha1.CreateRequest{
		ContainerId: "c1", SandboxId: "c1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX,
		Bundle: "relative/bundle", RuntimeHandler: "mica-light", Spec: []byte("{}"),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Zero(t, server.creates.Load(), "the request never reached the node agent")
}

// The shim connects to a node agent of its own minor release or one apart, and
// refuses one further; an unstamped side is not checked.
func TestDial_RefusesANodeAgentOutsideTheReleaseWindow(t *testing.T) {
	shimapi.SetShimRelease(t.Cleanup, "v0.3.0")
	for _, r := range []string{"v0.3.4", "v0.2.0", "v0.4.1", ""} {
		f := shimapifake.New()
		f.Release = r
		conn, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, f))
		require.NoError(t, err, r)
		_ = conn.Close()
	}
	f := shimapifake.New()
	f.Release = "v0.5.0"
	_, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, f))
	require.ErrorIs(t, err, shimapi.ErrOutsideWindow)
	assert.Contains(t, err.Error(), "the shim of v0.3.0 and the node agent of v0.5.0")
}

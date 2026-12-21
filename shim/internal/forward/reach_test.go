package forward_test

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
	"github.com/garamsh/mvmd/shim/internal/forward"
)

// serveAt serves fake on path and answers the function that stops it, which
// removes the socket as a stopping node agent does.
func serveAt(t *testing.T, fake *shimapifake.Fake, path string) func() {
	t.Helper()
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return srv.Stop
}

func connectBound(t *testing.T, fake *shimapifake.Fake, bound time.Duration) (*forward.Forwarder, func(), string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "shimapi")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "shim.sock")
	stop := serveAt(t, fake, path)
	f, err := forward.ConnectBound(t.Context(), forward.Config{RuntimeHandler: "mvmd-light", Socket: path}, bound)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return f, stop, path
}

func TestExec_WaitsForNodeAgentThatComesBack(t *testing.T) {
	fake := shimapifake.New()
	f, stop, path := connectBound(t, fake, 20*time.Second)
	createSandbox(t, f, "pod-1")
	_, err := f.Start(t.Context(), "pod-1", "")
	require.NoError(t, err)

	stop()
	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "the socket is gone")
	go func() {
		time.Sleep(1500 * time.Millisecond)
		serveAt(t, fake, path)
	}()

	require.NoError(t, f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{"args":["sh"]}`)}))
	_, ok := fake.Registered("pod-1", "e1")
	assert.True(t, ok)
}

func TestExec_FailsUnavailableAfterTheBound(t *testing.T) {
	fake := shimapifake.New()
	f, stop, _ := connectBound(t, fake, 2*time.Second)
	createSandbox(t, f, "pod-1")
	stop()

	start := time.Now()
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrUnavailable)
	assert.GreaterOrEqual(t, time.Since(start), 2*time.Second, "not before the bound")
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestExec_NodeAgentErrorReturnsAtOnce(t *testing.T) {
	f, _, _ := connectBound(t, shimapifake.New(), 20*time.Second)
	start := time.Now()
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "absent", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrNotFound)
	assert.Less(t, time.Since(start), 2*time.Second)
}

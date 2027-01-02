package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// socketPath answers a Unix socket path short enough for the 107 bytes a
// socket's path may take, which t.TempDir can exceed.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mica-node")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "micad.sock")
}

// waitForever is a shim API whose Wait never answers, as a running
// process's does not.
type waitForever struct {
	v1alpha1.UnimplementedShimServiceServer
	waiting chan struct{}
}

func (w *waitForever) Wait(ctx context.Context, _ *v1alpha1.WaitRequest) (*v1alpha1.WaitResponse, error) {
	close(w.waiting)
	<-ctx.Done()
	return nil, ctx.Err()
}

// The node agent's stop does not wait for a shim's Wait, which is open for its
// process's life, until the kubelet kills it: it closes it after the grace.
func TestStopWithin_ClosesTheCallsAShimKeepsOpenAfterTheGrace(t *testing.T) {
	socket := socketPath(t)
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	api := &waitForever{waiting: make(chan struct{})}
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, api)
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient("passthrough:///"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	waited := make(chan error, 1)
	go func() {
		_, err := v1alpha1.NewShimServiceClient(conn).Wait(t.Context(), &v1alpha1.WaitRequest{ContainerId: "pod-1"})
		waited <- err
	}()
	<-api.waiting

	began := time.Now()
	stopped := make(chan struct{})
	go func() {
		stopWithin(srv, 200*time.Millisecond)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waits on a Wait that never answers")
	}
	assert.GreaterOrEqual(t, time.Since(began), 200*time.Millisecond, "calls in progress have the grace to finish")
	require.Error(t, <-waited, "the Wait is closed, which the shim asks again (ADR 0197)")
}

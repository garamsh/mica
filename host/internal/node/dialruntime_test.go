package node

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// runtimeSocket answers a Unix socket path short enough for the 107 bytes a
// socket's path may take, which t.TempDir can exceed.
func runtimeSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mica-node")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "micad.sock")
}

// A handler's runtime socket that is not served yet, as while its micad starts
// beside the node agent, is waited for, not a failure of the node agent.
func TestDialRuntime_WaitsForTheSocketToBeServed(t *testing.T) {
	socket := runtimeSocket(t)
	_, err := os.Stat(socket)
	require.ErrorIs(t, err, os.ErrNotExist, "setup: the socket is not served when the dial begins")

	served := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		lis, err := net.Listen("unix", socket)
		if err != nil {
			close(served)
			return
		}
		srv := grpc.NewServer()
		t.Cleanup(srv.Stop)
		close(served)
		_ = srv.Serve(lis)
	}()

	conn, err := DialRuntime(t.Context(), "mica-light", socket, []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, 50*time.Millisecond, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	<-served
	assert.Equal(t, connectivity.Ready, conn.GetState())
}

// endedAtTheDial is a context that ends while a dial fails for a reason of its
// own: the dial does not see it end, and its caller finds it ended.
type endedAtTheDial struct{ context.Context }

func (endedAtTheDial) Err() error { return context.Canceled }

// onLog calls itself for each line logged through it.
type onLog func()

func (f onLog) Write(line []byte) (int, error) {
	f()
	return len(line), nil
}

// A wait the node agent's stop ends answers the stop, and what it waited for,
// whether the stop comes during a dial or between two.
func TestDialRuntime_EndsWithTheNodeAgentsStop(t *testing.T) {
	requireStopped := func(t *testing.T, ctx context.Context, log *slog.Logger) {
		t.Helper()
		_, err := DialRuntime(ctx, "mica-light", runtimeSocket(t), nil, time.Hour, log)
		require.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	t.Run("during a dial", func(t *testing.T) {
		requireStopped(t, endedAtTheDial{t.Context()}, slog.New(slog.DiscardHandler))
	})
	t.Run("between two dials", func(t *testing.T) {
		// The first dial that fails is logged before the wait for the next.
		ctx, stop := context.WithCancel(t.Context())
		requireStopped(t, ctx, slog.New(slog.NewTextHandler(onLog(stop), nil)))
	})
}

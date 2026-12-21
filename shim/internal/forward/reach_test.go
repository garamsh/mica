package forward_test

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

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
	"github.com/garamsh/mvmd/shim/internal/forward"
)

// serveAt serves fake on path and answers the function that stops it, which
// removes the socket as a stopping node agent does.
func serveAt(t *testing.T, fake v1alpha1.ShimServiceServer, path string) func() {
	t.Helper()
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return srv.Stop
}

func connectBound(t *testing.T, fake v1alpha1.ShimServiceServer, bound time.Duration) (*forward.Forwarder, func(), string) {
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
	time.Sleep(300 * time.Millisecond) // the client notices the closed connection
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
	time.Sleep(300 * time.Millisecond) // the client notices the closed connection

	start := time.Now()
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrUnavailable)
	assert.GreaterOrEqual(t, time.Since(start), 2*time.Second, "not before the bound")
	assert.Less(t, time.Since(start), 4*time.Second, "the bound is taken once, however often the connection changes state")
	assert.Contains(t, err.Error(), "shim.sock", "the error names the socket")
}

func TestExec_NodeAgentErrorReturnsAtOnce(t *testing.T) {
	f, _, _ := connectBound(t, shimapifake.New(), 20*time.Second)
	start := time.Now()
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "absent", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrNotFound)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// execAnswering is a node agent whose Exec runs on, counting its calls.
type execAnswering struct {
	*shimapifake.Fake
	calls atomic.Int32
	exec  func(context.Context) error
}

func (e *execAnswering) Exec(ctx context.Context, _ *v1alpha1.ExecRequest) (*v1alpha1.ExecResponse, error) {
	e.calls.Add(1)
	return nil, e.exec(ctx)
}

// A status the node agent answers is the call's answer, Unavailable included,
// and the call is sent once.
func TestExec_NodeAgentUnavailableIsAnsweredOnce(t *testing.T) {
	agent := &execAnswering{Fake: shimapifake.New(), exec: func(context.Context) error {
		return status.Error(codes.Unavailable, "the node agent cannot read the size")
	}}
	f, _, _ := connectBound(t, agent, 20*time.Second)
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrUnavailable)
	assert.Contains(t, err.Error(), "cannot read the size")
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, 1, agent.calls.Load())
}

// A call the node agent had taken when its connection broke is not sent again.
func TestExec_CallLostInFlightIsNotSentAgain(t *testing.T) {
	var stop func()
	agent := &execAnswering{Fake: shimapifake.New()}
	agent.exec = func(ctx context.Context) error {
		go stop()
		<-ctx.Done()
		return ctx.Err()
	}
	f, stopFn, path := connectBound(t, agent, 5*time.Second)
	stop = stopFn
	go func() {
		time.Sleep(time.Second)
		serveAt(t, agent, path)
	}()
	err := f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrUnavailable)
	time.Sleep(2 * time.Second)
	assert.EqualValues(t, 1, agent.calls.Load())
}

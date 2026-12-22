package forward_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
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
	return serve(t, fake, lis)
}

// serve serves fake on lis and answers the function that stops it.
func serve(t *testing.T, fake v1alpha1.ShimServiceServer, lis net.Listener) func() {
	t.Helper()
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

// The connection's retries do not grow with the outage, so a waiting call is
// answered soon after the socket is back. Under grpc-go's default backoff the
// next retry after six seconds away is seconds off.
func TestExec_AnsweredSoonAfterALongerOutageEnds(t *testing.T) {
	fake := shimapifake.New()
	f, stop, path := connectBound(t, fake, forward.ReachBound)
	createSandbox(t, f, "pod-1")
	_, err := f.Start(t.Context(), "pod-1", "")
	require.NoError(t, err)

	stop()
	time.Sleep(300 * time.Millisecond) // the client notices the closed connection
	answered := make(chan error, 1)
	go func() {
		answered <- f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	}()
	time.Sleep(6 * time.Second)
	back := time.Now()
	serveAt(t, fake, path)

	require.NoError(t, <-answered)
	assert.Less(t, time.Since(back), 1500*time.Millisecond)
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
	if err := e.exec(ctx); err != nil {
		return nil, err
	}
	return &v1alpha1.ExecResponse{}, nil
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

// cutListener breaks the connections it accepted while it goes on listening.
type cutListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *cutListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.conns = append(l.conns, conn)
	}
	return conn, err
}

func (l *cutListener) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.conns {
		_ = conn.Close()
	}
	l.conns = nil
}

// A call the node agent had taken when its connection broke is not sent again.
// The node agent stays reachable, so a second send would reach it.
func TestExec_CallLostInFlightIsNotSentAgain(t *testing.T) {
	dir, err := os.MkdirTemp("", "shimapi")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "shim.sock")
	inner, err := net.Listen("unix", path)
	require.NoError(t, err)
	lis := &cutListener{Listener: inner}

	agent := &execAnswering{Fake: shimapifake.New()}
	agent.exec = func(ctx context.Context) error {
		if agent.calls.Load() > 1 {
			return nil
		}
		go lis.cut()
		<-ctx.Done()
		return ctx.Err()
	}
	serve(t, agent, lis)
	f, err := forward.ConnectBound(t.Context(), forward.Config{RuntimeHandler: "mvmd-light", Socket: path}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	err = f.Exec(t.Context(), forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{}`)})
	require.ErrorIs(t, err, forward.ErrUnavailable)
	assert.EqualValues(t, 1, agent.calls.Load())
}

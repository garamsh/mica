package runtimeapifake

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Dial serves the fake over an in-memory listener and returns a connection to it, which checks
// no request on the client's side. The server and the connection end with the test.
func (s *Server) Dial(t testing.TB) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	v1alpha2.RegisterRuntimeServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///runtimeapifake",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatalf("connect to the fake: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		s.Stop()
		srv.Stop()
	})
	return conn
}

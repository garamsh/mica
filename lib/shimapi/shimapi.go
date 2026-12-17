// Package shimapi dials the mvmd shim API on the node agent's Unix socket.
// The service stubs live in the version packages beside it, such as v1alpha1.
package shimapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// Version is the shim API version this module's client speaks.
const Version = "v1alpha1"

// DefaultSocket is where the node agent serves the shim API on a node.
const DefaultSocket = "/run/mvmd/node/shim.sock"

// ErrVersionNotServed is returned by Dial when the node agent does not serve
// Version.
var ErrVersionNotServed = errors.New("shim API version not served")

// validator is implemented by request messages that check their own fields.
type validator interface{ Validate() error }

// Dial connects to the shim API on the Unix socket at path, asks the node
// agent which versions it serves, and returns once it has answered that it
// serves Version. A request that fails its own Validate is refused with an
// InvalidArgument status before it is sent. Authentication is the socket's
// filesystem permissions; no credentials are sent. opts come after Dial's own
// options, such as a stats handler that measures and traces each call.
func Dial(ctx context.Context, path string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	var (
		mu      sync.Mutex
		dialErr error
	)
	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", addr)
		mu.Lock()
		dialErr = err
		mu.Unlock()
		return conn, err
	}
	conn, err := grpc.NewClient("passthrough:///"+path, append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
		grpc.WithUnaryInterceptor(validateRequest),
	}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", path, err)
	}
	conn.Connect()
	for state := conn.GetState(); state != connectivity.Ready; state = conn.GetState() {
		if state == connectivity.TransientFailure || !conn.WaitForStateChange(ctx, state) {
			_ = conn.Close()
			mu.Lock()
			err := dialErr
			mu.Unlock()
			if err == nil {
				err = ctx.Err()
			}
			return nil, fmt.Errorf("dial %s: %w", path, err)
		}
	}
	info, err := v1alpha1.NewShimServiceClient(conn).Info(ctx, &v1alpha1.InfoRequest{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("dial %s: info: %w", path, err)
	}
	if !slices.Contains(info.GetApiVersions(), Version) {
		_ = conn.Close()
		return nil, fmt.Errorf("dial %s: %w: the node agent serves %v, not %s", path, ErrVersionNotServed, info.GetApiVersions(), Version)
	}
	return conn, nil
}

func validateRequest(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if v, ok := req.(validator); ok {
		if err := v.Validate(); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}

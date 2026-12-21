package forward

import (
	"context"
	"time"

	"google.golang.org/grpc"
)

// ConnectBound is Connect with a bound of its own on the wait for the node
// agent.
func ConnectBound(ctx context.Context, cfg Config, bound time.Duration, opts ...grpc.DialOption) (*Forwarder, error) {
	return connect(ctx, cfg, bound, opts...)
}

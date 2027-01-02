package node

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc"

	"github.com/garamsh/mica/lib/runtimeapi"
)

// RuntimeRetry is how long a host waits between dials of a handler's
// runtime socket that is not served yet, as while its micad starts beside it
// (ADR 0201).
const RuntimeRetry = time.Second

// DialRuntime dials the runtime socket of handler, asking again every retry
// until it is served or ctx ends: the handlers' micad start beside the node
// agent and serve their socket only once their Machines are restored, so a
// socket not served yet is waited for, not a failure.
func DialRuntime(ctx context.Context, handler, socket string, opts []grpc.DialOption, retry time.Duration, log *slog.Logger) (*grpc.ClientConn, error) {
	waiting := false
	for {
		conn, err := runtimeapi.Dial(ctx, socket, opts...)
		if err == nil {
			if waiting {
				log.Info("the runtime socket is served", "handler", handler, "socket", socket)
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		if !waiting {
			log.Info("waiting for the runtime socket", "handler", handler, "socket", socket, "error", err)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(retry):
		}
	}
}

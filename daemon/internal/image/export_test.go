package image

import "context"

// WhenJoined makes a service call f for each Pull that waits for a pull
// already running, so a test releases the pull only once its callers joined.
func WhenJoined(f func()) Option {
	return func(s *service) { s.joined = f }
}

// EndLeft is one pass of Watch.
func EndLeft(ctx context.Context, svc Service) { svc.(*service).endLeft(ctx) }

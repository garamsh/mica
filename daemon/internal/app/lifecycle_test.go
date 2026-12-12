package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/daemon/internal/app"
)

// A daemon told to stop in the instant between its readiness and its first
// accept ends cleanly: the stopper may stop the server before Serve begins,
// and that is a shutdown, not an error.
func TestLifecycle_AStopBeforeTheServerServesEndsWithoutAnError(t *testing.T) {
	a, err := app.New(testConfig(t))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.HoldBeforeServe(a, func(g *grpc.Server) {
		cancel()
		g.Stop() // what the stopper does on the cancelled context
	})
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

// The control: a server stopped while the context is still live is not a
// shutdown the daemon was asked for, so Serve still reports it.
func TestLifecycle_AStopBeforeTheContextEndsIsStillAnError(t *testing.T) {
	a, err := app.New(testConfig(t))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.HoldBeforeServe(a, func(g *grpc.Server) {
		g.Stop()
		require.NoError(t, ctx.Err())
	})
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, grpc.ErrServerStopped)
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

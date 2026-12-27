package machine_test

import (
	"context"
	"io"
	"math"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Row "Connect guest port", column Needs.
func TestGuestPort_Needs(t *testing.T) {
	ctx := context.Background()
	const port = 5000
	serve := func(e *env) {
		for _, p := range []uint32{machine.GuestAgentPort, port} {
			e.driver.ServeGuest("m", p, func(c net.Conn) {
				defer c.Close()
				_, _ = io.WriteString(c, "hello")
			})
		}
	}
	for _, from := range []machine.State{machine.StateCreated, machine.StateStopped, machine.StateFaulted, machine.StatePaused} {
		t.Run("refused when "+from.String(), func(t *testing.T) {
			e := newEnv()
			e.inState(t, "m", from)
			serve(e)
			_, _, err := e.svc.GuestPort(ctx, "m", port)
			requireKind(t, err, machine.ErrPreconditionFailed)
			e.requireState(t, "m", from)
		})
	}
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	serve(e)
	conn, run, err := e.svc.GuestPort(ctx, "m", port)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "hello", readN(t, conn, 5))
	assert.NotEmpty(t, run)

	for _, p := range []uint32{0, machine.GuestAgentPort, math.MaxUint32} {
		_, _, err := e.svc.GuestPort(ctx, "m", p)
		requireKind(t, err, machine.ErrInvalid)
	}
	_, _, err = e.svc.GuestPort(ctx, "m", port+1)
	requireKind(t, err, machine.ErrPreconditionFailed)
	_, _, err = e.svc.GuestPort(ctx, "absent", port)
	requireKind(t, err, machine.ErrNotFound)
	e.requireState(t, "m", machine.StateRunning)
}

// A client that has two of a Machine's descriptors can tell whether one run gave both.
func TestGuestPort_NamesTheRunTheConnectionIsOf(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	run := func() string {
		t.Helper()
		e.driver.ServeGuest("m", 5000, func(c net.Conn) { _ = c.Close() })
		conn, run, err := e.svc.GuestPort(ctx, "m", 5000)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		return run
	}
	first := run()
	assert.Equal(t, first, run(), "the same run")
	require.NoError(t, e.svc.Pause(ctx, "m"))
	require.NoError(t, e.svc.Resume(ctx, "m"))
	assert.Equal(t, first, run(), "a pause ends no run")
	require.NoError(t, e.svc.Stop(ctx, "m", time.Second))
	require.NoError(t, e.svc.Start(ctx, "m"))
	assert.NotEqual(t, first, run(), "another start")

	second := run()
	entered, release := e.driver.Hold("guest-conn")
	refused := make(chan error, 1)
	go func() {
		_, _, err := e.svc.GuestPort(ctx, "m", 5000)
		refused <- err
	}()
	<-entered
	require.NoError(t, e.svc.Stop(ctx, "m", time.Second))
	require.NoError(t, e.svc.Start(ctx, "m"))
	release()
	requireKind(t, <-refused, machine.ErrPreconditionFailed)
	assert.NotEqual(t, second, run())
}

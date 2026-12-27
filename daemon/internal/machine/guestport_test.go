package machine_test

import (
	"context"
	"io"
	"math"
	"net"
	"testing"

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
			_, err := e.svc.GuestPort(ctx, "m", port)
			requireKind(t, err, machine.ErrPreconditionFailed)
			e.requireState(t, "m", from)
		})
	}
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	serve(e)
	conn, err := e.svc.GuestPort(ctx, "m", port)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "hello", readN(t, conn, 5))

	for _, p := range []uint32{0, machine.GuestAgentPort, math.MaxUint32} {
		_, err := e.svc.GuestPort(ctx, "m", p)
		requireKind(t, err, machine.ErrInvalid)
	}
	_, err = e.svc.GuestPort(ctx, "m", port+1)
	requireKind(t, err, machine.ErrPreconditionFailed)
	_, err = e.svc.GuestPort(ctx, "absent", port)
	requireKind(t, err, machine.ErrNotFound)
	e.requireState(t, "m", machine.StateRunning)
}

package machine

import (
	"context"
	"errors"
	"math"
	"net"
	"time"
)

// guestPortTimeout bounds the wait for the guest to take a connection.
const guestPortTimeout = 5 * time.Second

// GuestPort implements Service. Like Console it takes no lock on the Machine
// and changes no state.
func (s *service) GuestPort(ctx context.Context, id MachineID, port uint32) (net.Conn, error) {
	if port <= GuestAgentPort || port == math.MaxUint32 {
		return nil, fail(ErrInvalid, "port %d is not one a program of the guest is reached at", port)
	}
	rec, err := s.machine(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	state := rec.Machine.State
	s.mu.Unlock()
	if state != StateRunning {
		return nil, fail(ErrPreconditionFailed, "Machine %q is %s; a guest's port needs Running", id, state)
	}
	ctx, cancel := context.WithTimeout(ctx, guestPortTimeout)
	defer cancel()
	conn, err := s.driver.GuestConn(ctx, id, port)
	if errors.Is(err, ErrGuestUnreachable) {
		return nil, fail(ErrPreconditionFailed, "nothing in the guest of Machine %q answers on port %d", id, port)
	}
	if err != nil {
		return nil, fail(ErrFailed, "connect to port %d of the guest: %v", port, err)
	}
	return conn, nil
}

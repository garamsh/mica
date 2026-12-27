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
// and changes no state, so it looks at the run before and after it connects: a
// connection made while one run went on is that run's.
func (s *service) GuestPort(ctx context.Context, id MachineID, port uint32) (net.Conn, string, error) {
	if port <= GuestAgentPort || port == math.MaxUint32 {
		return nil, "", fail(ErrInvalid, "port %d is not one a program of the guest is reached at", port)
	}
	run, err := s.runningRun(id)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, guestPortTimeout)
	defer cancel()
	conn, err := s.driver.GuestConn(ctx, id, port)
	if errors.Is(err, ErrGuestUnreachable) {
		return nil, "", fail(ErrPreconditionFailed, "nothing in the guest of Machine %q answers on port %d", id, port)
	}
	if err != nil {
		return nil, "", fail(ErrFailed, "connect to port %d of the guest: %v", port, err)
	}
	after, err := s.runningRun(id)
	if err == nil && after != run {
		err = fail(ErrPreconditionFailed, "Machine %q was started again meanwhile", id)
	}
	if err != nil {
		return nil, "", errors.Join(err, conn.Close())
	}
	return conn, run, nil
}

// runningRun is the run of a Machine that is Running.
func (s *service) runningRun(id MachineID) (string, error) {
	rec, err := s.machine(id)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	state, run := rec.Machine.State, rec.Machine.Run
	s.mu.Unlock()
	if state != StateRunning {
		return "", fail(ErrPreconditionFailed, "Machine %q is %s; a guest's port needs Running", id, state)
	}
	return run, nil
}

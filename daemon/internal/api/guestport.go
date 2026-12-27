package api

import (
	"context"
	"errors"
	"os"

	"github.com/garamsh/mica/daemon/internal/api/handover"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ConnectGuestPort opens the connection and answers the ticket its descriptor
// is given for on the second socket (ADR 0236). micad reads none of its bytes.
func (s *Server) ConnectGuestPort(ctx context.Context, req *v1alpha2.ConnectGuestPortRequest) (*v1alpha2.ConnectGuestPortResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	conn, run, err := s.machines.GuestPort(ctx, id, req.GetPort())
	if err != nil {
		return nil, status(err)
	}
	defer conn.Close()
	socket, ok := conn.(interface{ File() (*os.File, error) })
	if !ok {
		return nil, status(errors.New("the Driver's connection to the guest has no descriptor"))
	}
	f, err := socket.File()
	if err != nil {
		return nil, status(err)
	}
	ticket, err := s.offer(id, f)
	if err != nil {
		return nil, err
	}
	return &v1alpha2.ConnectGuestPortResponse{Ticket: ticket, Run: run}, nil
}

// offer leaves f, which it takes, for the client that brings the ticket.
func (s *Server) offer(id machine.MachineID, f *os.File) ([]byte, error) {
	ticket, err := s.desk.Offer(string(id), f)
	if errors.Is(err, handover.ErrTooMany) {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED, err.Error())
	}
	return ticket, status(err)
}

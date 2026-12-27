package api

import (
	"context"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func (s *Server) AttachSharedMemory(ctx context.Context, req *v1alpha2.AttachSharedMemoryRequest) (*v1alpha2.AttachSharedMemoryResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.AttachSharedMemory(ctx, id, req.GetSizeBytes()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.AttachSharedMemoryResponse{Machine: m}, err
}

func (s *Server) DetachSharedMemory(ctx context.Context, req *v1alpha2.DetachSharedMemoryRequest) (*v1alpha2.DetachSharedMemoryResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.DetachSharedMemory(ctx, id); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.DetachSharedMemoryResponse{Machine: m}, err
}

// OpenSharedMemory answers the ticket the memory's descriptor is given for on
// the second socket (ADR 0236). micad reads none of it.
func (s *Server) OpenSharedMemory(ctx context.Context, req *v1alpha2.OpenSharedMemoryRequest) (*v1alpha2.OpenSharedMemoryResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	opened, err := s.machines.OpenSharedMemory(ctx, id)
	if err != nil {
		return nil, status(err)
	}
	ticket, err := s.offer(id, opened.File)
	if err != nil {
		return nil, err
	}
	return &v1alpha2.OpenSharedMemoryResponse{Ticket: ticket, OffsetBytes: machine.SharedMemoryOffset, Run: opened.Run, Memory: opened.ID}, nil
}

package runtimeapifake

import (
	"cmp"
	"context"
	"crypto/rand"
	"strconv"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// sharingMachine returns the Machine a call on shared memory names. s.mu is held.
func (s *Server) sharingMachine(id string) (*machine, error) {
	if id == "" {
		return nil, invalid("machine_id is empty")
	}
	if !s.capable(v1alpha2.Capability_CAPABILITY_SHARED_MEMORY) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the node shares no memory with guests")
	}
	m, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	switch m.pb.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED, v1alpha2.MachineState_MACHINE_STATE_FAULTED:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" is "+m.pb.GetState().String())
	}
	return m, nil
}

// AttachSharedMemory implements v1alpha2.RuntimeServiceServer.
func (s *Server) AttachSharedMemory(_ context.Context, req *v1alpha2.AttachSharedMemoryRequest) (*v1alpha2.AttachSharedMemoryResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.sharingMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if has := m.pb.GetSharedMemoryBytes(); has != 0 && has != req.GetSizeBytes() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" has shared memory of "+strconv.FormatUint(has, 10)+" bytes; detach it first")
	}
	m.pb.SharedMemoryBytes = req.GetSizeBytes()
	return &v1alpha2.AttachSharedMemoryResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// DetachSharedMemory implements v1alpha2.RuntimeServiceServer.
func (s *Server) DetachSharedMemory(_ context.Context, req *v1alpha2.DetachSharedMemoryRequest) (*v1alpha2.DetachSharedMemoryResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.sharingMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	m.pb.SharedMemoryBytes, m.memory = 0, ""
	return &v1alpha2.DetachSharedMemoryResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// OpenSharedMemory implements v1alpha2.RuntimeServiceServer. The fake has no second socket, so a
// ticket it answers is good for nothing.
func (s *Server) OpenSharedMemory(_ context.Context, req *v1alpha2.OpenSharedMemoryRequest) (*v1alpha2.OpenSharedMemoryResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.sharingMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if m.pb.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING || m.pb.GetSharedMemoryBytes() == 0 {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is not Running with shared memory")
	}
	m.run, m.memory = cmp.Or(m.run, rand.Text()), cmp.Or(m.memory, rand.Text())
	return &v1alpha2.OpenSharedMemoryResponse{Ticket: make([]byte, 32), OffsetBytes: 2 << 20, Run: m.run, Memory: m.memory}, nil
}

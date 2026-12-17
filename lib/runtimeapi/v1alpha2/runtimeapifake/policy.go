package runtimeapifake

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// SetNetworkPolicy implements v1alpha2.RuntimeServiceServer (release 3): the policy becomes the
// Machine's in every state but Faulted, which is refused, and the policy in effect changes
// nothing. The fake has no tap, so a Running Machine takes it as a stopped one does.
func (s *Server) SetNetworkPolicy(_ context.Context, req *v1alpha2.SetNetworkPolicyRequest) (*v1alpha2.SetNetworkPolicyResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+req.GetMachineId()+" is Faulted; only stop and delete apply")
	}
	if err := req.GetPolicy().Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	policy := proto.CloneOf(req.GetPolicy())
	if policy == nil {
		policy = &v1alpha2.NetworkPolicy{}
	}
	m.pb.NetworkPolicy = policy
	return &v1alpha2.SetNetworkPolicyResponse{Machine: proto.CloneOf(m.pb)}, nil
}

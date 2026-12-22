package runtimeapifake

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// fence is a deadline: the node's, or one Machine's own fence (runtime-api.md, Fencing deadline).
type fence struct {
	machineID string
	phase     v1alpha2.DeadlinePhase
	length    time.Duration
	expiry    time.Time
	number    uint64
	timer     *time.Timer
}

func (f *fence) armed() bool { return f.phase == v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED }

func (f *fence) cancel() {
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
}

func (f *fence) status(now time.Time) *v1alpha2.DeadlineStatus {
	phase := f.phase
	if phase == v1alpha2.DeadlinePhase_DEADLINE_PHASE_UNSPECIFIED {
		phase = v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED
	}
	st := &v1alpha2.DeadlineStatus{Phase: phase, LastRenewalNumber: f.number}
	if f.length > 0 {
		st.Length = durationpb.New(f.length)
	}
	if f.armed() {
		st.Remaining = durationpb.New(max(f.expiry.Sub(now), 0))
	}
	return st
}

// target is the fence a request names: the node's, or the Machine's own. s.mu is held.
func (s *Server) target(machineID string) (*fence, error) {
	if machineID == "" {
		return &s.deadline, nil
	}
	m, ok := s.machines[machineID]
	switch {
	case !ok:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no Machine "+machineID)
	case m.fence == nil:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+machineID+" was not created fenced")
	}
	return m.fence, nil
}

// RenewDeadline implements v1alpha2.RuntimeServiceServer.
func (s *Server) RenewDeadline(_ context.Context, req *v1alpha2.RenewDeadlineRequest) (*v1alpha2.RenewDeadlineResponse, error) {
	length := req.GetLength().AsDuration()
	if req.GetLength() == nil || length <= 0 {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the length is not a positive duration")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	now := s.now()
	if req.GetRenewalNumber() > f.number {
		kind := v1alpha2.DeadlineEvent_KIND_RENEWED
		if !f.armed() {
			kind = v1alpha2.DeadlineEvent_KIND_ARMED
		}
		f.cancel()
		f.phase = v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED
		f.length = length
		f.expiry = now.Add(length)
		f.number = req.GetRenewalNumber()
		expiry := f.expiry
		f.timer = time.AfterFunc(length, func() { s.lapse(f, expiry) })
		s.emitDeadline(f.machineID, kind)
	}
	return &v1alpha2.RenewDeadlineResponse{Status: f.status(now)}, nil
}

// InspectDeadline implements v1alpha2.RuntimeServiceServer.
func (s *Server) InspectDeadline(_ context.Context, req *v1alpha2.InspectDeadlineRequest) (*v1alpha2.InspectDeadlineResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	return &v1alpha2.InspectDeadlineResponse{Status: f.status(s.now())}, nil
}

// lapse ends what the fence covers once its expiry passes, unless a renewal moved the expiry
// since the timer was set: the node's deadline stops every Running or Paused Machine by force, a
// Machine's own fence stops that Machine.
func (s *Server) lapse(f *fence, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !f.armed() || !f.expiry.Equal(expiry) {
		return
	}
	f.timer = nil
	f.phase = v1alpha2.DeadlinePhase_DEADLINE_PHASE_EXPIRED
	s.emitDeadline(f.machineID, v1alpha2.DeadlineEvent_KIND_EXPIRED)
	if f.machineID != "" {
		if m, ok := s.machines[f.machineID]; ok && m.running() {
			m.pb.LastFailureReason = "the Machine's own fence lapsed and ended its VMM"
			m.pb.FenceLapsedAt = timestampOf(s.now())
			s.setState(m, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
		}
		return
	}
	for _, m := range sortedValues(s.machines) {
		if m.running() {
			s.setState(m, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
		}
	}
	f.phase = v1alpha2.DeadlinePhase_DEADLINE_PHASE_STOPPED_EVERYTHING
}

package session

import (
	"context"
	"sync"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// halt stops what is in the halt's scope. It takes no lease and no place in the queue. It is called
// with the computer locked; one of the computer asks the policy apart from the caller, and is done
// whether or not the session goes on.
func (s *Session) halt(id uint64, r *computerv1alpha1.Halt) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.halted = true
		s.stop()
		s.answerHalted(id)
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		s.c.arrivals++
		arrival, before, done := s.c.arrivals, s.haltsDone, make(chan struct{})
		s.haltsDone = done
		// A client with as many halts under way as it may have requests waits here.
		s.c.mu.Unlock()
		s.halting <- struct{}{}
		s.c.mu.Lock()
		go func() {
			s.haltComputer(id, r.GetRole(), arrival)
			<-s.halting
			if before != nil {
				<-before
			}
			close(done)
		}()
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
	}
}

func (s *Session) answerHalted(id uint64) {
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Halted{Halted: &computerv1alpha1.Halted{Epoch: s.epoch}}})
}

func (s *Session) haltComputer(id uint64, role computerv1alpha1.Role, arrival uint64) {
	decision := s.mayFor(role, computerapi.ActionHalt)
	s.c.mu.Lock()
	if s.refuseFor(id, role, decision) {
		s.c.mu.Unlock()
		return
	}
	s.role = role
	s.c.lastHalt = max(s.c.lastHalt, arrival)
	// A person's halt is not made an agent's by a later one (CC-28).
	if s.c.haltedBy != rolePerson {
		s.c.haltedBy = role
	}
	// The session that asked may be over, and is stopped all the same.
	if _, open := s.c.sessions[s]; !open && role == roleAgent {
		s.epoch++
	}
	for other := range s.c.sessions {
		if other.role != roleAgent {
			continue
		}
		other.epoch++
		if other != s {
			other.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_EpochRaised{
				EpochRaised: &computerv1alpha1.EpochRaised{Epoch: other.epoch},
			}}, "epoch")
		}
	}
	// What an agent's session started ends, also when that session is over (CC-27). A person's
	// process goes on, also one an agent's session attached to: that session's input is dropped here
	// and refused from now on.
	for _, p := range s.c.procs {
		if p.role == roleAgent {
			s.c.stopProcess(p)
		} else {
			p.dropInput(func(i *inputPiece) bool { return i.role == roleAgent })
		}
	}
	s.c.stopDevices(roleAgent, func(*device) bool { return true })
	var calls sync.WaitGroup
	for call := range s.c.calls {
		calls.Go(func() { s.c.haltCall(call) })
	}
	s.c.tellState()
	s.c.changed()
	s.c.mu.Unlock()
	// Saved before it is answered, so that a restart after the answer keeps the halt. One that cannot
	// be saved holds all the same, and the saving is tried again.
	_ = s.c.persist()
	// The answer says that no agent's call goes on, so the policy has said by then whose each is.
	calls.Wait()
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.answerHalted(id)
}

// mayFor asks the policy whether the session may do action on the computer in role. It is called
// with the computer unlocked.
func (s *Session) mayFor(role computerv1alpha1.Role, action computerapi.Action) Decision {
	if !validRole(role) {
		return Refuse
	}
	ctx, cancel := context.WithTimeout(s.c.ctx, haltAskTimeout)
	defer cancel()
	return s.c.decide(ctx, s.principalNow(), Ask{Action: computerapi.ActionRoleAssume, Role: role}, Ask{Action: action})
}

// refuseFor refuses a request on the computer in role that may not be done, and answers whether it
// may not.
func (s *Session) refuseFor(id uint64, role computerv1alpha1.Role, d Decision) bool {
	switch {
	case !validRole(role):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "role is required")
	case s.otherRole(role):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the session has the other role")
	default:
		return s.refuseDecision(id, d)
	}
	return true
}

// stop ends what the session has under way, and raises its epoch so that nothing sent before is done.
// Of the processes it reaches, it ends those it started and those it took over (CC-26). One that
// another open session started goes on, without the input this session gave it.
func (s *Session) stop() {
	s.epoch++
	for _, p := range s.procs {
		switch {
		case s.owns(p):
			s.c.stopProcess(p)
		default:
			p.dropInput(func(i *inputPiece) bool { return i.by == s })
		}
	}
	s.c.stopDevices(s.role, func(d *device) bool { l := d.held[s.role]; return l != nil && l.s == s })
}

// owns answers whether p is the session's own: it started p, or the session that did is over and it
// holds a lease on processes.
func (s *Session) owns(p *process) bool {
	return p.starter == s || (p.starter.ended && s.reachesProcesses())
}

func (s *Session) reachesProcesses() bool {
	for _, l := range s.leases {
		if l.capability == computerapi.CapabilityProcess {
			return true
		}
	}
	return false
}

func (s *Session) resume(r *computerv1alpha1.Resume, q queued) {
	id := q.req.GetId()
	decision := Allow
	if r.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
		// The halts of the computer sent before it are done first.
		if q.after != nil {
			select {
			case <-q.after:
			case <-s.ctx.Done():
				return
			}
		}
		decision = s.mayFor(r.GetRole(), computerapi.ActionResume)
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.ended {
		return
	}
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		if s.halts != q.halts {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "a halt came after")
			return
		}
		s.halted = false
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		switch {
		case s.refuseFor(id, r.GetRole(), decision):
			return
		case s.c.lastHalt > q.arrivals:
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "a halt came after")
			return
		case s.c.haltedBy == rolePerson && r.GetRole() != rolePerson:
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "a person halted the computer")
			return
		}
		s.role = r.GetRole()
		s.c.haltedBy = computerv1alpha1.Role_ROLE_UNSPECIFIED
		s.c.changed()
		s.c.tellState()
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Resumed{Resumed: &computerv1alpha1.Resumed{Epoch: s.epoch}}})
}

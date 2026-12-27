package session

import (
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// halt stops what is in the halt's scope. It takes no lease and no place in the queue.
func (s *Session) halt(id uint64, r *computerv1alpha1.Halt) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		s.halted = true
		s.stop()
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if !s.mayFor(id, r.GetRole(), computerapi.ActionHalt) {
			return
		}
		defer s.c.mu.Unlock()
		s.role = r.GetRole()
		// A person's halt is not made an agent's by a later one (CC-28).
		if s.c.haltedBy != rolePerson {
			s.c.haltedBy = r.GetRole()
		}
		for other := range s.c.sessions {
			if other.role != roleAgent {
				continue
			}
			other.stop()
			if other != s {
				other.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_EpochRaised{
					EpochRaised: &computerv1alpha1.EpochRaised{Epoch: other.epoch},
				}}, "epoch")
			}
		}
		// Also what an agent started in a session that is over (CC-27).
		for _, p := range s.c.procs {
			if p.role == roleAgent {
				s.c.stopProcess(p)
			}
		}
		s.c.tellState()
	default:
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Halted{Halted: &computerv1alpha1.Halted{Epoch: s.epoch}}})
}

// mayFor answers whether the session may do action on the computer in role. It refuses the request
// when it may not, and returns with the computer locked when it may.
func (s *Session) mayFor(id uint64, role computerv1alpha1.Role, action computerapi.Action) bool {
	decision := Refuse
	if validRole(role) {
		decision = s.decide(s.principalNow(), Ask{Action: computerapi.ActionRoleAssume, Role: role}, Ask{Action: action})
	}
	s.c.mu.Lock()
	switch {
	case s.ended:
	case !validRole(role):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "role is required")
	case s.otherRole(role):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the session has the other role")
	case s.refuseDecision(id, decision):
	default:
		return true
	}
	s.c.mu.Unlock()
	return false
}

// stop ends what the session has under way, and raises its epoch so that nothing sent before is done.
func (s *Session) stop() {
	s.epoch++
	for _, p := range s.procs {
		s.c.stopProcess(p)
	}
}

func (s *Session) resume(id uint64, r *computerv1alpha1.Resume, halts uint64) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		if s.halts != halts {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "a halt came after")
			return
		}
		s.halted = false
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if !s.mayFor(id, r.GetRole(), computerapi.ActionResume) {
			return
		}
		defer s.c.mu.Unlock()
		switch {
		case s.halts != halts:
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "a halt came after")
			return
		case s.c.haltedBy == rolePerson && r.GetRole() != rolePerson:
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "a person halted the computer")
			return
		}
		s.role = r.GetRole()
		s.c.haltedBy = computerv1alpha1.Role_ROLE_UNSPECIFIED
		s.c.tellState()
	default:
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Resumed{Resumed: &computerv1alpha1.Resumed{Epoch: s.epoch}}})
}

package session

import (
	"crypto/rand"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// refuseDecision refuses the request unless d allows it, and answers whether it did.
func (s *Session) refuseDecision(id uint64, d Decision) bool {
	switch d {
	case Allow:
		return false
	case Unavailable:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, "")
	case Refuse:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "")
	}
	return true
}

func leaseAsks(role computerv1alpha1.Role, fresh bool) []Ask {
	return []Ask{
		{Action: computerapi.ActionRoleAssume, Role: role, Fresh: fresh},
		{Action: computerapi.ActionProcess, Fresh: fresh},
	}
}

func validRole(r computerv1alpha1.Role) bool { return r == roleAgent || r == rolePerson }

// otherRole answers whether the session took a request that names a role that is not role.
func (s *Session) otherRole(role computerv1alpha1.Role) bool { return s.role != 0 && s.role != role }

func ttlOf(asked *durationpb.Duration) time.Duration {
	if asked == nil {
		return defaultTTL
	}
	return min(max(asked.AsDuration(), minTTL), maxTTL)
}

func (s *Session) principalNow() Principal {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.principal
}

func (s *Session) acquire(id uint64, r *computerv1alpha1.Acquire) {
	var reason computerv1alpha1.RefusalReason
	var why string
	switch {
	case r.GetCapability() != computerapi.CapabilityProcess:
		reason, why = computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such capability"
	case !validRole(r.GetRole()):
		reason, why = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "role is required"
	case r.GetMode() != computerv1alpha1.Mode_MODE_UNSPECIFIED || r.GetStill() != nil || r.GetWatch() != nil:
		reason, why = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "a lease on processes has no mode, still or watch"
	}
	decision := Allow
	if reason == 0 {
		decision = s.c.decide(s.ctx, s.principalNow(), leaseAsks(r.GetRole(), false)...)
	}

	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch {
	case s.ended:
	case reason != 0:
		s.refuse(id, reason, why)
	case s.refuseLease(id, r, decision):
	case s.c.power == asleep:
		s.waking++
		go s.acquireAwake(id, r)
	default:
		s.grant(id, r)
	}
}

// refuseLease refuses the lease r asks for unless d allows it and the session may have it, and answers
// whether it did. A lease that waits for the computer to wake is counted as one the session has.
func (s *Session) refuseLease(id uint64, r *computerv1alpha1.Acquire, d Decision) bool {
	switch {
	case s.refuseDecision(id, d):
	case s.otherRole(r.GetRole()):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the session has the other role")
	case len(s.leases)+s.waking >= leasesPerSession:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many leases")
	default:
		return false
	}
	return true
}

// acquireAwake grants the lease r asks for once the computer woke for it. A wake takes its time, in
// which the session's other requests go on and a right may be lost, so the policy is asked again.
func (s *Session) acquireAwake(id uint64, r *computerv1alpha1.Acquire) {
	err := s.c.wakeUp(s.ctx)
	// Also where that failed: the computer may be awake all the same.
	decision := s.c.decide(s.ctx, s.principalNow(), leaseAsks(r.GetRole(), true)...)
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.waking--
	switch {
	case s.ended:
	case s.lapsed(nil):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
	case s.refuseLease(id, r, decision):
	case s.c.power == asleep:
		s.c.log.Warn("a computer does not wake for a lease", "error", err)
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "the computer does not wake")
	default:
		s.grant(id, r)
	}
}

func (s *Session) grant(id uint64, r *computerv1alpha1.Acquire) {
	s.role = r.GetRole()
	s.c.last++
	l := &lease{id: "lease-" + strconv.FormatUint(s.c.last, 10), role: r.GetRole(), ttl: ttlOf(r.GetTtl())}
	l.until = time.Now().Add(l.ttl)
	l.timer = time.AfterFunc(l.ttl, func() { s.expireLease(l) })
	s.leases[l.id] = l
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Acquired{
		Acquired: &computerv1alpha1.Acquired{Lease: l.id, Ttl: durationpb.New(l.ttl)},
	}})
}

func (s *Session) expireLease(l *lease) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch left := time.Until(l.until); {
	case s.leases[l.id] != l:
	case left > 0:
		l.timer.Reset(left)
	default:
		s.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_EXPIRED)
	}
}

func (s *Session) loseLease(l *lease, reason computerv1alpha1.LeaseLostReason) {
	s.endLease(l)
	s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_LeaseLost{
		LeaseLost: &computerv1alpha1.LeaseLost{Lease: l.id, Reason: reason},
	}}, "")
}

// endLease ends l and what depends on it.
func (s *Session) endLease(l *lease) {
	l.timer.Stop()
	delete(s.leases, l.id)
	for _, p := range s.c.procs {
		if p.lease == l && p.endOfLife == computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE {
			s.c.stopProcess(p)
		}
	}
}

func (s *Session) release(id uint64, name string) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	l := s.leases[name]
	if l == nil {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
		return
	}
	s.endLease(l)
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_LeaseReleased{LeaseReleased: &computerv1alpha1.LeaseReleased{}}})
}

// renew extends the session and its leases, after asking the policy again for each (CC-10, CC-44).
func (s *Session) renew(id uint64, r *computerv1alpha1.Renew) {
	s.c.mu.Lock()
	was, nonce := s.principal, s.nonce
	leases := make([]*lease, 0, len(s.leases))
	for _, l := range s.leases {
		leases = append(leases, l)
	}
	s.c.mu.Unlock()

	now, err := s.c.authority.Renew(s.ctx, was, Renewal{Token: r.GetToken(), Proof: r.GetProof(), Nonce: nonce})
	if err != nil || now.caller() != was.caller() {
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "the credential does not renew the session")
		return
	}
	asks := []Ask{{Action: computerapi.ActionDescribe, Fresh: true}}
	if s.named != computerv1alpha1.Role_ROLE_UNSPECIFIED {
		asks = append(asks, Ask{Action: computerapi.ActionRoleAssume, Role: s.named, Fresh: true})
	}
	// Leases ask the same questions, and a policy that is slow to answer is not to outlast them.
	known := map[Ask]Decision{}
	session := s.c.decideOnce(s.ctx, now, known, asks...)
	decisions, unavailable := map[*lease]Decision{}, session == Unavailable
	for _, l := range leases {
		decisions[l] = s.c.decideOnce(s.ctx, now, known, leaseAsks(l.role, true)...)
		unavailable = unavailable || decisions[l] == Unavailable
	}

	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch {
	case s.ended:
		return
	case session == Refuse:
		s.c.end(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_FORBIDDEN)
		return
	}
	// What was refused ends now, whether or not the rest could be decided.
	var lost []*lease
	for l, d := range decisions {
		if d == Refuse && s.leases[l.id] == l {
			lost = append(lost, l)
		}
	}
	slices.SortFunc(lost, func(a, b *lease) int { return strings.Compare(a.id, b.id) })
	if unavailable {
		s.refuseDecision(id, Unavailable)
	} else {
		at := time.Now()
		s.principal, s.nonce, s.until = now, rand.Text(), at.Add(sessionTTL)
		got := &computerv1alpha1.Renewed{NowNs: s.c.nowNS(), Nonce: s.nonce}
		for l, d := range decisions {
			if d == Allow && s.leases[l.id] == l {
				l.until = at.Add(l.ttl)
				got.Leases = append(got.Leases, l.id)
			}
		}
		slices.Sort(got.Leases)
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Renewed{Renewed: got}})
	}
	for _, l := range lost {
		s.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_FORBIDDEN)
	}
}

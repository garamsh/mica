package session

import (
	"context"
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

// leaseAsks are the rights a lease on capability needs (CC-9).
func leaseAsks(capability string, mode computerv1alpha1.Mode, role computerv1alpha1.Role, fresh bool) []Ask {
	use := Ask{Action: computerapi.ActionProcess, Fresh: fresh}
	if capability != computerapi.CapabilityProcess {
		use.Device, _, _ = strings.Cut(capability, "/")
		use.Action = computerapi.ActionDeviceWatch
		if mode == computerv1alpha1.Mode_MODE_CONTROL {
			use.Action = computerapi.ActionDeviceControl
		}
	}
	return []Ask{{Action: computerapi.ActionRoleAssume, Role: role, Fresh: fresh}, use}
}

func (l *lease) asks(fresh bool) []Ask {
	mode := computerv1alpha1.Mode_MODE_WATCH
	if l.control {
		mode = computerv1alpha1.Mode_MODE_CONTROL
	}
	return leaseAsks(l.capability, mode, l.role, fresh)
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
	s.c.mu.Lock()
	refused := s.refusedAcquire(r)
	s.c.mu.Unlock()
	decision := Allow
	if refused == nil {
		decision = s.c.decide(s.ctx, s.principalNow(), leaseAsks(r.GetCapability(), r.GetMode(), r.GetRole(), false)...)
	}

	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch {
	case s.ended:
	case refused != nil:
		s.refuse(id, refused.GetReason(), refused.GetDetail())
	case s.refuseLease(id, r, decision):
	case s.c.power == asleep:
		s.waking++
		go s.acquireAwake(id, r)
	default:
		s.grant(id, r)
	}
}

// refusedAcquire answers why nobody gets the lease that r asks for, or nil.
func (s *Session) refusedAcquire(r *computerv1alpha1.Acquire) *computerv1alpha1.Refusal {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	const unsupported = computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED
	capability, control := r.GetCapability(), r.GetMode() == computerv1alpha1.Mode_MODE_CONTROL
	process := capability == computerapi.CapabilityProcess
	switch {
	case !process && s.c.device(capability) == nil:
		return refusal(unsupported, "no such capability")
	case !validRole(r.GetRole()):
		return refusal(invalid, "role is required")
	case process && (r.GetMode() != computerv1alpha1.Mode_MODE_UNSPECIFIED || r.GetStill() != nil || r.GetWatch() != nil):
		return refusal(invalid, "a lease on processes has no mode, still or watch")
	case process:
		return nil
	case !control && r.GetMode() != computerv1alpha1.Mode_MODE_WATCH:
		return refusal(invalid, "mode is required")
	case r.GetStill() != nil && (!control || r.GetRole() != rolePerson || r.GetStill().AsDuration() <= 0):
		return refusal(invalid, "still is for a person who controls")
	case control && r.GetWatch() != nil:
		return refusal(invalid, "only a watch has what a watch needs")
	case control && !controllable(capability):
		return refusal(unsupported, "the device takes no actions")
	case control:
		return nil
	}
	switch capability {
	case computerapi.CapabilityMonitor:
		switch {
		case r.GetMonitor() == nil:
			return refusal(invalid, "a watch of the monitor names its formats")
		case r.GetMonitor().GetReaders() > s.c.maxReaders():
			return refusal(invalid, "too many readers")
		}
	case computerapi.CapabilitySpeaker:
		if r.GetSpeaker().GetFormat() == nil {
			return refusal(invalid, "a watch of the speaker names its format")
		}
	case computerapi.CapabilityElements:
		if r.GetElements() == nil {
			return refusal(invalid, "a watch of the elements says so")
		}
	default:
		return refusal(unsupported, "its state comes with its control")
	}
	return nil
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
		return s.refuseDevice(id, r)
	}
	return true
}

// refuseDevice refuses a lease on a device that another client controls, or that is down, and answers
// whether it did. One of a computer that sleeps is down until it woke for the lease.
func (s *Session) refuseDevice(id uint64, r *computerv1alpha1.Acquire) bool {
	if r.GetCapability() == computerapi.CapabilityProcess {
		return false
	}
	d := s.c.device(r.GetCapability())
	switch {
	case d == nil:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such capability")
	case s.c.power != asleep && !d.up:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
	case r.GetMode() == computerv1alpha1.Mode_MODE_CONTROL && d.held[r.GetRole()] != nil:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HELD, "another client controls it")
	default:
		return false
	}
	return true
}

// acquireAwake grants the lease r asks for once the computer woke for it. A wake takes its time, in
// which the session's other requests go on and a right may be lost, so the policy is asked again.
func (s *Session) acquireAwake(id uint64, r *computerv1alpha1.Acquire) {
	ctx, cancel := context.WithTimeout(s.ctx, wakeTimeout)
	defer cancel()
	err := s.c.wake(ctx)
	s.c.whenUp(ctx, r.GetCapability())
	// Also where that failed: the computer may be awake all the same.
	decision := s.c.decide(s.ctx, s.principalNow(), leaseAsks(r.GetCapability(), r.GetMode(), r.GetRole(), true)...)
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

// grant gives the lease that nothing refuses any more, but a watch whose device cannot begin it.
func (s *Session) grant(id uint64, r *computerv1alpha1.Acquire) {
	s.c.last++
	l := &lease{
		id: "lease-" + strconv.FormatUint(s.c.last, 10), s: s, capability: r.GetCapability(), control: r.GetMode() == computerv1alpha1.Mode_MODE_CONTROL,
		role: r.GetRole(), still: r.GetStill().AsDuration(), ttl: ttlOf(r.GetTtl()),
	}
	got := &computerv1alpha1.Acquired{Lease: l.id, Ttl: durationpb.New(l.ttl)}
	if r.GetMode() == computerv1alpha1.Mode_MODE_WATCH {
		w, refused := s.watch(l, r)
		if refused != nil {
			s.refuse(id, refused.GetReason(), refused.GetDetail())
			return
		}
		l.watch = w
		if m := l.monitor(); m != nil {
			got.Format = m.driven.Format()
		}
	}
	if l.control {
		got.MaxPending = maxPending
	}
	s.role = l.role
	l.until = time.Now().Add(l.ttl)
	l.timer = time.AfterFunc(l.ttl, func() { s.expireLease(l) })
	s.leases[l.id] = l
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Acquired{Acquired: got}})
	if d := s.c.device(l.capability); l.control && d != nil && s.leases[l.id] == l {
		s.c.hold(d, l)
		s.tellDevice(l, d)
	}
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
	if l.watch != nil {
		l.watch.close()
	}
	if d := s.c.device(l.capability); d != nil && l.control {
		s.c.unhold(d, l)
		s.c.settlePerson()
	}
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
		decisions[l] = s.c.decideOnce(s.ctx, now, known, l.asks(true)...)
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
	slices.SortFunc(lost, byID)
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

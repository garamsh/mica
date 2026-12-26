package computerfake

import (
	"bytes"
	"crypto/rand"
	"maps"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// session is one control connection and what it holds.
type session struct {
	c      *Computer
	id     string
	token  string
	caller Caller
	// url is the control connection's, for the proof of a renewal; bearer says that the session was
	// opened with a token.
	url    string
	bearer bool
	nonce  string

	conn   *wire.Conn
	ended  bool
	outbox []outgoing
	// sequences counts the events of each stream.
	sequences map[string]uint64

	epoch  uint64
	halted bool
	leases map[string]*lease
	acts   map[string]*action
	// observed are the last observations, oldest first.
	observed []*observation
	lastObs  uint64

	media    *wire.Conn
	mediaOut []mediaOut
	mediaSeq map[string]uint64
	readers  map[string]*reader
	procs    map[string]*process
}

// outgoing is a message that waits for the control connection. A later one with the same latest takes
// its place.
type outgoing struct {
	msg    *computerv1alpha1.ControlMessage
	latest string
}

type lease struct {
	id         string
	s          *session
	capability string
	role       computerv1alpha1.Role
	control    bool
	ttl        time.Duration
	until      time.Time
	// still is how long after their last action a person gives the devices back; 0 is never.
	still time.Duration
	watch *watch
}

type observation struct {
	id         uint64
	generation uint64
	// serial is the desk's change the observation shows, up to it.
	serial uint64
	frame  bool
	size   [2]int
	nodes  int
}

func refusal(reason computerv1alpha1.RefusalReason, detail string) *computerv1alpha1.Refusal {
	return &computerv1alpha1.Refusal{Reason: reason, Detail: detail}
}

func (c *Computer) openSession(conn *wire.Conn, caller Caller, url string, bearer bool) *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &session{
		c: c, id: rand.Text(), token: rand.Text(), caller: caller, url: url, bearer: bearer, nonce: rand.Text(), conn: conn, epoch: 1,
		sequences: map[string]uint64{}, leases: map[string]*lease{}, acts: map[string]*action{},
		mediaSeq: map[string]uint64{}, readers: map[string]*reader{}, procs: map[string]*process{},
	}
	c.sessions[s.id] = s
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Welcome{Welcome: &computerv1alpha1.Welcome{
		Session: s.id, MediaToken: s.token, Epoch: s.epoch, State: c.state(), NowNs: c.nowNS(), Nonce: s.nonce,
	}}}, "")
	if c.closed {
		c.endSession(s)
	}
	return s
}

// endSession ends the session's leases with its connections.
func (c *Computer) endSession(s *session) {
	if s.ended {
		return
	}
	s.ended = true
	for _, l := range slices.Collect(maps.Values(s.leases)) {
		c.endLease(l)
	}
	for _, out := range s.mediaOut {
		out.drop()
	}
	s.mediaOut = nil
	delete(c.sessions, s.id)
	_ = s.conn.Close()
	if s.media != nil {
		_ = s.media.Close()
	}
	c.changed.Broadcast()
}

func (s *session) push(m *computerv1alpha1.ControlMessage, latest string) {
	if latest != "" {
		s.outbox = slices.DeleteFunc(s.outbox, func(o outgoing) bool { return o.latest == latest })
	}
	s.outbox = append(s.outbox, outgoing{msg: m, latest: latest})
	s.c.changed.Broadcast()
}

func (s *session) answer(id uint64, a *computerv1alpha1.Answer) {
	a.Id = id
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Answer{Answer: a}}, "")
}

func (s *session) refuse(id uint64, reason computerv1alpha1.RefusalReason, detail string) {
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Refusal{Refusal: refusal(reason, detail)}})
}

func (s *session) header(sequences map[string]uint64, stream, source string, guest bool, causes []*computerv1alpha1.Cause) *computerv1alpha1.EventHeader {
	sequences[stream]++
	now := s.c.nowNS()
	h := &computerv1alpha1.EventHeader{
		Stream: stream, Sequence: sequences[stream], HappenedNs: now, HappenedClock: computerv1alpha1.Clock_CLOCK_COMPUTER,
		ArrivedNs: now, Generation: s.c.generation, Causes: causes, Source: source, Trust: computerv1alpha1.Trust_TRUST_HOST,
	}
	if guest && !s.c.faults[faultSaysHostForGuest] {
		h.HappenedClock, h.Trust = computerv1alpha1.Clock_CLOCK_GUEST, computerv1alpha1.Trust_TRUST_GUEST
	}
	return h
}

// event sends an event the host itself tells.
func (s *session) event(stream string, e *computerv1alpha1.ControlEvent, latest string) {
	e.Header = s.header(s.sequences, stream, "computer", false, nil)
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Event{Event: e}}, latest)
}

// leaseEvent sends an event of a lease's device.
func (s *session) leaseEvent(l *lease, e *computerv1alpha1.ControlEvent, guest bool, latest string, causes ...*computerv1alpha1.Cause) {
	e.Header = s.header(s.sequences, l.id, l.capability, guest, causes)
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Event{Event: e}}, latest)
}

func (s *session) sendControl() {
	c := s.c
	for {
		c.mu.Lock()
		for len(s.outbox) == 0 && !s.ended {
			c.changed.Wait()
		}
		if s.ended {
			c.mu.Unlock()
			return
		}
		m := s.outbox[0].msg
		s.outbox = s.outbox[1:]
		c.mu.Unlock()
		if err := s.conn.Send(m); err != nil {
			_ = s.conn.Close()
			return
		}
	}
}

// asks are the questions one lease needs answered.
func asks(caller Caller, role computerv1alpha1.Role, capability string, control bool) []Ask {
	what := Ask{Caller: caller, Action: computerapi.ActionProcess}
	if capability != computerapi.CapabilityProcess {
		what.Action, what.Device = computerapi.ActionDeviceWatch, deviceName(capability)
		if control {
			what.Action = computerapi.ActionDeviceControl
		}
	}
	return []Ask{{Caller: caller, Action: computerapi.ActionRoleAssume, Role: role}, what}
}

// decide answers the worst of the decisions.
func (c *Computer) decide(asks []Ask) Decision {
	worst := Allow
	for _, a := range asks {
		if a.Action == computerapi.ActionRoleAssume && c.faults[faultRoleIsNotAsked] {
			continue
		}
		switch c.ask(a) {
		case Refuse:
			return Refuse
		case Unavailable:
			worst = Unavailable
		case Allow:
		}
	}
	return worst
}

// control does what req asks, and answers false when the session is over.
func (c *Computer) control(s *session, req *computerv1alpha1.ControlRequest) bool {
	if req.GetId() == 0 {
		return false
	}
	if wire.UnknownField(req) && !c.faults[faultIgnoresUnknownFields] {
		c.mu.Lock()
		defer c.mu.Unlock()
		s.refuse(req.GetId(), computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, "")
		return true
	}
	// The policy is asked before the computer is locked.
	decision := Allow
	var renewals map[string]Decision
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Acquire:
		decision = c.decide(asks(s.caller, r.Acquire.GetRole(), r.Acquire.GetCapability(), r.Acquire.GetMode() == computerv1alpha1.Mode_MODE_CONTROL))
	case *computerv1alpha1.ControlRequest_Renew:
		renewals = c.renewals(s)
	case *computerv1alpha1.ControlRequest_Halt:
		if r.Halt.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
			decision = c.decide([]Ask{{Caller: s.caller, Action: computerapi.ActionRoleAssume, Role: r.Halt.GetRole()}, {Caller: s.caller, Action: computerapi.ActionHalt}})
		}
	case *computerv1alpha1.ControlRequest_Resume:
		if r.Resume.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
			decision = c.decide([]Ask{{Caller: s.caller, Action: computerapi.ActionRoleAssume, Role: r.Resume.GetRole()}, {Caller: s.caller, Action: computerapi.ActionResume}})
		}
	}
	people := c.callsOfPeople(req)

	c.mu.Lock()
	defer c.mu.Unlock()
	if s.ended {
		return false
	}
	id := req.GetId()
	switch decision {
	case Refuse:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "")
		return true
	case Unavailable:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, "")
		return true
	case Allow:
	}
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Acquire:
		c.acquire(s, id, r.Acquire)
	case *computerv1alpha1.ControlRequest_Renew:
		c.renew(s, id, r.Renew, renewals)
	case *computerv1alpha1.ControlRequest_ReleaseLease:
		l := s.leases[r.ReleaseLease.GetLease()]
		if l == nil {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
			break
		}
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_LeaseReleased{LeaseReleased: &computerv1alpha1.LeaseReleased{}}})
		c.endLease(l)
	case *computerv1alpha1.ControlRequest_SetReaders:
		c.setReaders(s, id, r.SetReaders)
	case *computerv1alpha1.ControlRequest_Act:
		c.act(s, id, r.Act)
	case *computerv1alpha1.ControlRequest_Cancel:
		c.cancel(s, id, r.Cancel.GetKey())
	case *computerv1alpha1.ControlRequest_Halt:
		c.halt(s, id, r.Halt, people)
	case *computerv1alpha1.ControlRequest_Resume:
		c.resume(s, id, r.Resume)
	case *computerv1alpha1.ControlRequest_StartProcess:
		c.startProcess(s, id, r.StartProcess)
	case *computerv1alpha1.ControlRequest_AttachProcess:
		c.attachProcess(s, id, r.AttachProcess)
	case *computerv1alpha1.ControlRequest_SignalProcess:
		c.signalProcess(s, id, r.SignalProcess)
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the request is empty")
	}
	return true
}

func validRole(r computerv1alpha1.Role) bool { return r == agent || r == person }

func (c *Computer) acquire(s *session, id uint64, r *computerv1alpha1.Acquire) {
	invalid := func(why string) { s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, why) }
	isProcess := r.GetCapability() == computerapi.CapabilityProcess
	d := c.devices[r.GetCapability()]
	if d == nil && (!isProcess || slices.Contains(c.opts.Without, computerapi.CapabilityProcess)) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such capability")
		return
	}
	control := r.GetMode() == computerv1alpha1.Mode_MODE_CONTROL
	switch {
	case !validRole(r.GetRole()):
		invalid("role is required")
		return
	case isProcess != (r.GetMode() == computerv1alpha1.Mode_MODE_UNSPECIFIED):
		invalid("mode is required for a device, and for nothing else")
		return
	case r.GetStill() != nil && (r.GetRole() != person || !control || r.GetStill().AsDuration() <= 0):
		invalid("still is for a person who controls")
		return
	case r.GetWatch() != nil && (control || isProcess):
		invalid("only a watch has what a watch needs")
		return
	}
	if control && !controllable(r.GetCapability()) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the device takes no action")
		return
	}
	l := &lease{id: "lease-" + strconv.FormatUint(c.next(), 10), s: s, capability: r.GetCapability(), role: r.GetRole(), control: control, ttl: ttlOf(r.GetTtl()), still: r.GetStill().AsDuration()}
	got := &computerv1alpha1.Acquired{Lease: l.id, Ttl: durationpb.New(l.ttl)}
	if !control && !isProcess {
		w, reason, why := c.newWatch(s, l, r)
		if w == nil {
			s.refuse(id, reason, why)
			return
		}
		l.watch, got.Format = w, w.format
	}
	if control {
		got.MaxPending = maxPending
		if holder := d.held[l.role]; holder != nil {
			if !c.faults[faultLastClientWins] {
				s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HELD, "another client holds it")
				return
			}
			c.loseLease(holder, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_EXPIRED)
		}
	}
	c.wake()
	l.until = time.Now().Add(l.ttl)
	s.leases[l.id] = l
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Acquired{Acquired: got}})
	if control {
		d.held[l.role] = l
		c.tellHolders(d)
		c.tellDevice(d)
	}
	if l.watch != nil && l.watch.pool != nil {
		s.mediaOut = append(s.mediaOut, l.watch.pool.opened(l))
	}
	c.changed.Broadcast()
}

// renewals asks the policy again for each lease of s.
func (c *Computer) renewals(s *session) map[string]Decision {
	c.mu.Lock()
	leases := slices.Collect(maps.Values(s.leases))
	c.mu.Unlock()
	got := map[string]Decision{}
	for _, l := range leases {
		if c.faults[faultRenewalAsksNobody] {
			got[l.id] = Allow
			continue
		}
		got[l.id] = c.decide(asks(s.caller, l.role, l.capability, l.control))
	}
	return got
}

func (c *Computer) renew(s *session, id uint64, r *computerv1alpha1.Renew, decisions map[string]Decision) {
	if s.bearer {
		caller, err := c.callerOf(r.GetToken(), r.GetProof(), s.url, s.nonce)
		if err != nil || !caller.same(s.caller) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "the credential is not the session's caller's")
			return
		}
	} else if r.GetToken() != "" {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the session was opened with no token")
		return
	}
	for _, d := range decisions {
		if d == Unavailable {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, "")
			return
		}
	}
	s.nonce = rand.Text()
	got := &computerv1alpha1.Renewed{NowNs: c.nowNS(), Nonce: s.nonce}
	now := time.Now()
	var lost []*lease
	for _, l := range s.leases {
		d, asked := decisions[l.id]
		switch {
		case asked && d == Refuse:
			lost = append(lost, l)
		case asked:
			l.until = now.Add(l.ttl)
			got.Leases = append(got.Leases, l.id)
		}
	}
	slices.Sort(got.Leases)
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Renewed{Renewed: got}})
	for _, l := range lost {
		c.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_FORBIDDEN)
	}
}

func (c *Computer) loseLease(l *lease, reason computerv1alpha1.LeaseLostReason) {
	l.s.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_LeaseLost{LeaseLost: &computerv1alpha1.LeaseLost{Lease: l.id, Reason: reason}}}, "")
	c.endLease(l)
}

// endLease ends l and what depends on it.
func (c *Computer) endLease(l *lease) {
	s := l.s
	delete(s.leases, l.id)
	if l.watch != nil && l.watch.pool != nil {
		c.closePool(s, l.watch.pool)
	}
	if l.capability == computerapi.CapabilityProcess {
		for _, p := range c.procs {
			if p.lease == l && p.endOfLife == computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE {
				p.stop()
			}
		}
	}
	if d := c.devices[l.capability]; d != nil && l.control {
		if d.held[l.role] == l {
			delete(d.held, l.role)
		}
		mine := func(a *action) bool { return a.lease == l }
		c.cancelActions(d, mine)
		// While a person has the devices an agent holds nothing in them.
		if l.role == person || c.personSince.IsZero() {
			c.neutral(d)
		}
		c.tellHolders(d)
	}
	c.settlePerson(time.Now())
	c.changed.Broadcast()
}

func (c *Computer) tellHolders(d *device) {
	h := &computerv1alpha1.Holders{Capability: d.name, Roles: slices.Sorted(maps.Keys(d.held))}
	for _, s := range c.sessions {
		s.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_Holders{Holders: h}}, "holders "+d.name)
	}
}

// personActs notes an action of a person, which takes every device that takes actions.
func (c *Computer) personActs() {
	if c.faults[faultPersonDoesNotTakeOver] {
		return
	}
	first := c.personSince.IsZero()
	c.personSince = time.Now()
	if !first {
		return
	}
	for _, d := range c.devices {
		c.cancelActions(d, func(a *action) bool { return a.lease.role == agent })
		if controllable(d.name) {
			c.neutral(d)
		}
	}
	c.raise(false)
	c.tellState()
}

// settlePerson gives the devices back once the person who has them released them or is still.
func (c *Computer) settlePerson(now time.Time) {
	if c.personSince.IsZero() {
		return
	}
	still, forever, any := time.Duration(0), false, false
	for _, d := range c.devices {
		if l := d.held[person]; l != nil {
			any = true
			forever = forever || l.still == 0
			still = max(still, l.still)
		}
	}
	if any && (forever || now.Sub(c.personSince) < still) {
		return
	}
	c.personSince = time.Time{}
	c.raise(false)
	c.tellState()
}

func (c *Computer) halt(s *session, id uint64, r *computerv1alpha1.Halt, people map[*call]bool) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.halted = true
		c.stopSession(s, func(*lease) bool { return true })
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if !validRole(r.GetRole()) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "role is required")
			return
		}
		// A person's halt is not made an agent's by a later one.
		if c.haltedBy != person {
			c.haltedBy = r.GetRole()
		}
		for _, other := range c.sessions {
			ofAgent := func(l *lease) bool { return l.role == agent }
			if slices.ContainsFunc(slices.Collect(maps.Values(other.leases)), ofAgent) {
				c.stopSession(other, ofAgent)
				if other != s {
					other.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_EpochRaised{EpochRaised: &computerv1alpha1.EpochRaised{Epoch: other.epoch}}}, "epoch")
				}
			}
		}
		for call := range c.calls {
			if !people[call] && !c.faults[faultHaltLeavesExec] {
				call.prog.signal(sigKill)
			}
		}
		for _, d := range c.devices {
			if controllable(d.name) && c.personSince.IsZero() {
				c.neutral(d)
			}
		}
		c.tellState()
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Halted{Halted: &computerv1alpha1.Halted{Epoch: s.epoch}}})
}

// stopSession ends what the leases that in answers for have under way, and raises the epoch.
func (c *Computer) stopSession(s *session, in func(*lease) bool) {
	if !c.faults[faultHaltKeepsEpoch] {
		s.epoch++
	}
	for _, d := range c.devices {
		c.cancelActions(d, func(a *action) bool { return a.s == s && in(a.lease) })
		for role, l := range d.held {
			if l.s == s && in(l) && (role == person || c.personSince.IsZero()) {
				c.neutral(d)
			}
		}
	}
	for _, p := range s.procs {
		if in(p.leases[s]) {
			p.stop()
		}
	}
}

func (c *Computer) resume(s *session, id uint64, r *computerv1alpha1.Resume) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.halted = false
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if c.haltedBy == person && r.GetRole() != person && !c.faults[faultAgentResumesAPersonsHalt] {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "a person halted the computer")
			return
		}
		c.haltedBy = computerv1alpha1.Role_ROLE_UNSPECIFIED
		c.tellState()
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "scope is required")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Resumed{Resumed: &computerv1alpha1.Resumed{Epoch: s.epoch}}})
}

// sameAction answers whether two acts ask for the same thing.
func sameAction(a, b *computerv1alpha1.Act) bool {
	strip := func(m *computerv1alpha1.Act) []byte {
		m = proto.CloneOf(m)
		m.Epoch, m.ExpiresNs = 0, 0
		data, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil {
			return nil
		}
		return data
	}
	return bytes.Equal(strip(a), strip(b))
}

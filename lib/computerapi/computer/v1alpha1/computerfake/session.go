package computerfake

import (
	"bytes"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// session is one control connection and what it holds.
type session struct {
	c      *Computer
	id     string
	token  string
	caller Caller
	// url is the control connection's, for the proof of a renewal; bearer is the token last given, empty
	// for a session that was opened with none.
	url    string
	bearer string
	nonce  string
	until  time.Time
	// role is the one role of the session, once a request named it.
	role computerv1alpha1.Role
	// named is the role the upgrade named, if it did.
	named computerv1alpha1.Role
	// kept says that the session has the place that is kept for a person.
	kept bool
	// closedSlots are the slots of its pools that closed, which its client may still hold.
	closedSlots int

	conn   *wire.Conn
	ended  bool
	outbox []outgoing
	// unread is how many bytes wait in outbox.
	unread int
	// sequences counts the events of each stream.
	sequences map[string]uint64

	epoch  uint64
	halted bool
	// arrived counts the halts of the session that came, and halting is closed once those of the computer
	// it asked for were carried out.
	arrived uint64
	halting chan struct{}
	leases  map[string]*lease
	acts    map[string]*action
	// observed are the observations that may still be named, oldest first.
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
	size   int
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
	sent       time.Time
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

func (c *Computer) openSession(conn *wire.Conn, caller Caller, url, bearer string, named computerv1alpha1.Role, kept bool, leave func()) *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &session{
		c: c, id: rand.Text(), token: rand.Text(), caller: caller, url: url, bearer: bearer, nonce: rand.Text(), conn: conn, epoch: 1, role: named, named: named, kept: kept, until: time.Now().Add(c.opts.SessionTTL),
		sequences: map[string]uint64{}, leases: map[string]*lease{}, acts: map[string]*action{},
		mediaSeq: map[string]uint64{}, readers: map[string]*reader{}, procs: map[string]*process{},
	}
	if kept {
		c.endKept(caller)
	}
	leave()
	c.sessions[s.id] = s
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Welcome{Welcome: &computerv1alpha1.Welcome{
		Session: s.id, MediaToken: s.token, Epoch: s.epoch, State: c.state(), NowNs: c.nowNS(), Nonce: s.nonce, SessionTtl: durationpb.New(c.opts.SessionTTL),
	}}}, "")
	if c.closed {
		c.endSession(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_COMPUTER_GONE)
	}
	return s
}

// endKept ends the session that caller has on the place that is kept for a person.
func (c *Computer) endKept(caller Caller) {
	for _, s := range c.sessions {
		if s.kept && s.caller.same(caller) {
			c.endSession(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_REPLACED)
		}
	}
}

// endSession ends a session, and tells its client why where the computer had a reason of its own.
func (c *Computer) endSession(s *session, reason computerv1alpha1.SessionEndReason) {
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
	s.outbox = nil
	if reason == 0 || c.faults[faultEndsASessionUntold] {
		_ = s.conn.Close()
	} else {
		s.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_SessionEnded{SessionEnded: &computerv1alpha1.SessionEnded{Reason: reason}}}, "")
		// sendControl closes it once that was sent, and this if the client does not read.
		time.AfterFunc(time.Second, func() { _ = s.conn.Close() })
	}
	if s.media != nil {
		_ = s.media.Close()
	}
	c.changed.Broadcast()
}

func (s *session) push(m *computerv1alpha1.ControlMessage, latest string) {
	if latest != "" {
		s.outbox = slices.DeleteFunc(s.outbox, func(o outgoing) bool {
			if o.latest != latest {
				return false
			}
			s.unread -= o.size
			return true
		})
	}
	o := outgoing{msg: m, latest: latest, size: proto.Size(m)}
	s.outbox = append(s.outbox, o)
	s.unread += o.size
	if s.unread > maxUnread && !s.c.faults[faultBoundsNothing] {
		// Its reader sees the end and ends the session.
		_ = s.conn.Close()
	}
	s.c.changed.Broadcast()
}

func (s *session) answer(id uint64, a *computerv1alpha1.Answer) {
	if s.ended {
		return
	}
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
		if len(s.outbox) == 0 {
			c.mu.Unlock()
			_ = s.conn.Close()
			return
		}
		m := s.outbox[0].msg
		s.unread -= s.outbox[0].size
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

// unasked answers whether a fault keeps the policy from being asked for an action.
func (c *Computer) unasked(a computerapi.Action) bool {
	f, broken := map[computerapi.Action]fault{
		computerapi.ActionRoleAssume: faultRoleIsNotAsked, computerapi.ActionProcess: faultProcessIsNotAsked,
		computerapi.ActionHalt: faultHaltIsNotAsked, computerapi.ActionResume: faultResumeIsNotAsked,
	}[a]
	return broken && c.faults[f]
}

// decide answers the worst of the decisions.
func (c *Computer) decide(asks []Ask) Decision {
	worst := Allow
	for _, a := range asks {
		if c.unasked(a.Action) {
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

// lapsed answers whether the credential the session last gave has expired.
func (s *session) lapsed() bool {
	return s.bearer != "" && s.c.expired[s.bearer] && !s.c.faults[faultTakesAnExpiredCredential]
}

// needsCredential answers whether req may not be asked with a credential that expired.
func needsCredential(req *computerv1alpha1.ControlRequest) bool {
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Renew, *computerv1alpha1.ControlRequest_Cancel, *computerv1alpha1.ControlRequest_ReleaseLease:
		return false
	case *computerv1alpha1.ControlRequest_Halt:
		return r.Halt.GetScope() != computerv1alpha1.Scope_SCOPE_SESSION
	}
	return true
}

// hasOtherRole answers whether the session took a request that names the role that is not role.
func (s *session) hasOtherRole(role computerv1alpha1.Role) bool {
	return s.role != 0 && s.role != role && !s.c.faults[faultTakesBothRoles]
}

// control does what a request asks.
func (c *Computer) control(s *session, q queued) {
	req := q.req
	if wire.UnknownField(req) && !c.faults[faultIgnoresUnknownFields] {
		c.mu.Lock()
		defer c.mu.Unlock()
		s.refuse(req.GetId(), computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, "")
		return
	}
	// A halt that arrived is carried out, also when its session ended meanwhile.
	halts := req.GetHalt() != nil
	c.mu.Lock()
	if s.ended && !halts {
		// Its connection stays only for the last message.
		c.mu.Unlock()
		return
	}
	if needsCredential(req) && s.lapsed() {
		s.refuse(req.GetId(), computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	// The policy is asked before the computer is locked.
	decision := Allow
	var renewals map[string]Decision
	var renewed error
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Acquire:
		decision = c.decide(asks(s.caller, r.Acquire.GetRole(), r.Acquire.GetCapability(), r.Acquire.GetMode() == computerv1alpha1.Mode_MODE_CONTROL))
	case *computerv1alpha1.ControlRequest_Renew:
		renewals, renewed = c.renewals(s), c.checkRenewal(s, r.Renew)
	case *computerv1alpha1.ControlRequest_Halt:
		if r.Halt.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
			decision = c.decide([]Ask{{Caller: s.caller, Action: computerapi.ActionRoleAssume, Role: r.Halt.GetRole()}, {Caller: s.caller, Action: computerapi.ActionHalt}})
		}
	case *computerv1alpha1.ControlRequest_Resume:
		if r.Resume.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
			questions := []Ask{{Caller: s.caller, Action: computerapi.ActionResume}}
			if !c.faults[faultResumeAsksNoRole] {
				questions = append(questions, Ask{Caller: s.caller, Action: computerapi.ActionRoleAssume, Role: r.Resume.GetRole()})
			}
			// The halts this session asked for before it are carried out first.
			if q.after != nil && !c.faults[faultResumeOvertakesItsHalt] {
				<-q.after
			}
			decision = c.decide(questions)
		}
	}
	people := c.callsOfPeople(req)

	c.mu.Lock()
	defer c.mu.Unlock()
	if s.ended && !halts {
		return
	}
	id := req.GetId()
	switch decision {
	case Refuse:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "")
		return
	case Unavailable:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, "")
		return
	case Allow:
	}
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Acquire:
		c.acquire(s, id, r.Acquire)
	case *computerv1alpha1.ControlRequest_Renew:
		c.renew(s, id, r.Renew, renewed, renewals)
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
		if r.Halt.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
			c.lastHalt = max(c.lastHalt, q.arrivals)
		}
		c.halt(s, id, r.Halt, people)
	case *computerv1alpha1.ControlRequest_Resume:
		c.resume(s, q, r.Resume)
	case *computerv1alpha1.ControlRequest_StartProcess:
		c.startProcess(s, id, r.StartProcess)
	case *computerv1alpha1.ControlRequest_AttachProcess:
		c.attachProcess(s, id, r.AttachProcess)
	case *computerv1alpha1.ControlRequest_SignalProcess:
		c.signalProcess(s, id, r.SignalProcess)
	case *computerv1alpha1.ControlRequest_ListProcesses:
		c.listProcesses(s, id, r.ListProcesses)
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the request is empty")
	}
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
	if s.hasOtherRole(r.GetRole()) {
		invalid("the session has the other role")
		return
	}
	if d != nil && !d.restarts.IsZero() {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
		return
	}
	if len(s.leases) >= maxLeases && !c.faults[faultBoundsNothing] {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many leases")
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
	if !c.faults[faultAcquireDoesNotWake] {
		c.wake()
	}
	s.role = l.role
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
	// The session itself is asked for under the empty name.
	own := []Ask{{Caller: s.caller, Action: computerapi.ActionDescribe}}
	if s.named != 0 && !c.faults[faultForgetsTheNamedRole] {
		own = append(own, Ask{Caller: s.caller, Action: computerapi.ActionRoleAssume, Role: s.named})
	}
	got := map[string]Decision{"": c.decide(own)}
	for _, l := range leases {
		if c.faults[faultRenewalAsksNobody] {
			got[l.id] = Allow
			continue
		}
		questions := asks(s.caller, l.role, l.capability, l.control)
		if c.faults[faultRenewalAsksNoRole] {
			questions = questions[1:]
		}
		got[l.id] = c.decide(questions)
	}
	return got
}

// checkRenewal answers why the credential of a renewal is not one, or nil.
func (c *Computer) checkRenewal(s *session, r *computerv1alpha1.Renew) error {
	c.mu.Lock()
	bearer, nonce := s.bearer, s.nonce
	c.mu.Unlock()
	if bearer == "" {
		if r.GetToken() != "" {
			return errors.New("the session was opened with no token")
		}
		return nil
	}
	caller, err := c.callerOf(r.GetProof(), dpop.Request{Method: http.MethodGet, URL: s.url, Token: r.GetToken(), Nonce: nonce})
	if err == nil && !caller.same(s.caller) {
		err = errors.New("the credential is not the session's caller's")
	}
	return err
}

// renew extends the session and its leases.
func (c *Computer) renew(s *session, id uint64, r *computerv1alpha1.Renew, invalid error, decisions map[string]Decision) {
	if invalid != nil {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, invalid.Error())
		return
	}
	unanswered := slices.Contains(slices.Collect(maps.Values(decisions)), Unavailable)
	hidden := unanswered && c.faults[faultNoAnswerHidesARefusal]
	if decisions[""] == Refuse && !c.faults[faultRenewalAsksNobody] && !hidden {
		c.endSession(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_FORBIDDEN)
		return
	}
	if unanswered {
		// What was refused ends all the same, and the rest keeps the time it had.
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, "")
		for _, l := range slices.Collect(maps.Values(s.leases)) {
			if d, asked := decisions[l.id]; asked && d == Refuse && !hidden {
				c.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_FORBIDDEN)
			}
		}
		return
	}
	s.nonce, s.bearer, s.until = rand.Text(), r.GetToken(), time.Now().Add(c.opts.SessionTTL)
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
		if !c.faults[faultExpiredPoolIsFree] || time.Now().Before(l.until) {
			s.closedSlots += l.watch.pool.slots
		}
		c.closePool(s, l.watch.pool)
	}
	if l.capability == computerapi.CapabilityProcess {
		for _, p := range c.procs {
			if p.lease == l && p.endOfLife == computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE && (s.ended || !c.faults[faultExpiredLeaseLeavesItsProcess]) {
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
		if l.role == c.has() || c.faults[faultAnyLeaseEndLetsGo] {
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

// has answers the role that has the devices now.
func (c *Computer) has() computerv1alpha1.Role {
	if c.personSince.IsZero() {
		return agent
	}
	return person
}

// settlePerson gives the devices back, with nothing held down, once the person who has them released
// them or is still.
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
	for _, d := range c.devices {
		c.cancelActions(d, func(a *action) bool { return a.lease.role == person })
		if !c.faults[faultStillPersonHolds] {
			c.neutral(d)
		}
	}
	c.personSince = time.Time{}
	c.raise(false)
	c.tellState()
}

func (c *Computer) halt(s *session, id uint64, r *computerv1alpha1.Halt, people map[*call]bool) {
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.halted = true
		c.stopSession(s)
		for _, p := range s.procs {
			if s.owns(p) {
				p.stop()
			}
		}
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if !validRole(r.GetRole()) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "role is required")
			return
		}
		if s.hasOtherRole(r.GetRole()) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the session has the other role")
			return
		}
		s.role = r.GetRole()
		// A person's halt is not made an agent's by a later one.
		if c.haltedBy != person && (c.haltedBy == 0 || !c.faults[faultFirstHaltStays]) {
			c.haltedBy = r.GetRole()
		}
		for _, other := range c.sessions {
			if other.role != agent {
				continue
			}
			c.stopSession(other)
			if other != s {
				other.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_EpochRaised{EpochRaised: &computerv1alpha1.EpochRaised{Epoch: other.epoch}}}, "epoch")
			}
		}
		for _, p := range c.procs {
			attached := slices.ContainsFunc(slices.Collect(maps.Keys(p.leases)), func(s *session) bool { return !s.ended && s.role == agent })
			detached := !attached && c.faults[faultHaltLeavesDetached]
			if (p.role == agent && !detached) || (attached && c.faults[faultHaltEndsAPersonsProcess]) {
				p.stop()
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

// owns answers whether a halt of the session ends p: the session started it, or has a lease that reaches
// it while the session that started it is over.
func (s *session) owns(p *process) bool {
	if p.lease.s == s || s.c.faults[faultHaltEndsWhatIsOnlyAttached] {
		return true
	}
	l := p.leases[s]
	return p.lease.s.ended && l != nil && s.leases[l.id] == l && !s.c.faults[faultHaltLeavesWhatWasTakenOver]
}

// stopSession ends the actions the session has under way, and raises its epoch.
func (c *Computer) stopSession(s *session) {
	if !c.faults[faultHaltKeepsEpoch] {
		s.epoch++
	}
	for _, d := range c.devices {
		mine := func(a *action) bool { return a.s == s }
		if d.stalled && !c.faults[faultSilentStopIsCancelled] {
			if d.unanswered.IsZero() && ((d.running != nil && mine(d.running)) || slices.ContainsFunc(d.queue, mine)) {
				d.unanswered = time.Now()
			}
			continue
		}
		c.cancelActions(d, mine)
		for role, l := range d.held {
			if (l.s == s || c.faults[faultHaltStopsOtherSessions]) && role == c.has() {
				c.neutral(d)
			}
		}
	}
}

func (c *Computer) resume(s *session, q queued, r *computerv1alpha1.Resume) {
	id := q.req.GetId()
	later := s.arrived != q.halts && !c.faults[faultResumeUndoesALaterSessionHalt]
	if r.GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER {
		later = c.lastHalt > q.arrivals && !c.faults[faultResumeUndoesALaterHalt]
	}
	if later {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "a halt came after it")
		return
	}
	switch r.GetScope() {
	case computerv1alpha1.Scope_SCOPE_SESSION:
		s.halted = false
	case computerv1alpha1.Scope_SCOPE_COMPUTER:
		if !validRole(r.GetRole()) || s.hasOtherRole(r.GetRole()) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the role is required, and is the session's")
			return
		}
		if c.haltedBy == person && r.GetRole() != person && !c.faults[faultAgentResumesAPersonsHalt] {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN, "a person halted the computer")
			return
		}
		s.role = r.GetRole()
		if c.faults[faultComputerResumeEndsAll] {
			s.halted = false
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

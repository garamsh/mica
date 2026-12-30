package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// ErrEnded is Receive's answer once the session is over: its connections are to be closed.
var ErrEnded = errors.New("the session is over")

// Session is one control connection and what it holds. Its binding calls Handle from one goroutine
// and Receive from another, and Close when the connection ends.
type Session struct {
	c          *Computer
	id         string
	mediaToken string
	// kept says the session has the place that is kept for its caller as a person.
	kept bool
	// named is the role the upgrade named, if it named one.
	named computerv1alpha1.Role
	// halting holds a place for each halt of the computer that asks the policy.
	halting chan struct{}
	// ctx ends with the session, and bounds what is asked for it.
	ctx      context.Context
	cancel   context.CancelFunc
	requests chan queued
	ready    chan struct{}

	// What follows is guarded by c.mu.
	ended bool
	// reason is why it ended, and drop closes the control connection of its binding.
	reason    computerv1alpha1.SessionEndReason
	drop      func()
	principal Principal
	nonce     string
	until     time.Time
	timer     *time.Timer
	// role is the one role of the session, once a request named it (CC-46).
	role   computerv1alpha1.Role
	epoch  uint64
	halted bool
	// halts counts the halts of the session it asked, so that a Resume of the session sent before one
	// does not undo it. A halt of the computer has its own count, in arrivals.
	halts uint64
	// haltsDone is closed once every halt of the computer the session has sent so far is done.
	haltsDone <-chan struct{}
	// waiting holds the ids of the requests that wait for their answer.
	waiting map[uint64]bool
	leases  map[string]*lease
	// waking counts the leases that wait for the computer to wake.
	waking int
	// procs are the processes the session started or attached to, and signals how many of its
	// signals wait for the guest.
	procs   map[string]*process
	signals int
	media   *Media
	// onHost says that its client is on this host, by the binding of its control connection.
	onHost bool
	// acts are the session's actions by their keys, and endedActs those that ended, the longest ago
	// first, until they are forgotten.
	acts      map[string]*action
	endedActs []*action
	// observed is the number of its last observation, and present and solid the first of the generation
	// that an agent and that a person may name. pictures are the last ones', and pictureSize the size
	// of the last.
	observed, present, solid uint64
	pictures                 []observedPicture
	pictureSize              *monitorv1alpha1.Size
	outbox                   []outgoing
	unread                   int
	sequences                map[string]uint64
}

// queued is a request that waits for its turn.
type queued struct {
	req   *computerv1alpha1.ControlRequest
	halts uint64
	// arrivals and after are of a Resume: the computer's halts that had arrived by then, and the
	// end of the session's own among them.
	arrivals uint64
	after    <-chan struct{}
}

// outgoing is a message that waits to be received. A later one with the same latest takes its place.
type outgoing struct {
	msg    *computerv1alpha1.ControlMessage
	latest string
}

type lease struct {
	id string
	s  *Session
	// capability is what it is on, and control says that it controls that device.
	capability string
	control    bool
	role       computerv1alpha1.Role
	// still is how long a person who controls has to do nothing for an agent to act again; 0 is never.
	still time.Duration
	ttl   time.Duration
	until time.Time
	timer *time.Timer
	// pending are its actions that have not ended, and watch is what it is sent of the monitor.
	pending int
	watch   *monitorWatch
}

func byID(a, b *lease) int { return strings.Compare(a.id, b.id) }

// ID names the session, and MediaToken is the secret that opens its media connection.
func (s *Session) ID() string         { return s.id }
func (s *Session) MediaToken() string { return s.mediaToken }

// Close ends the session and its leases (CC-11).
func (s *Session) Close() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.end(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_UNSPECIFIED)
}

// end ends s. With a reason the client is told it, as the last message.
func (c *Computer) end(s *Session, reason computerv1alpha1.SessionEndReason) {
	if s.ended {
		return
	}
	s.timer.Stop()
	for _, l := range s.leases {
		s.endLease(l)
	}
	if c.on != nil {
		c.on.driven.SessionEnded(s.id)
	}
	for _, a := range s.endedActs {
		c.forgetAction(a)
	}
	for _, p := range s.procs {
		delete(p.reached, s)
	}
	s.outbox, s.unread = nil, 0
	if reason != computerv1alpha1.SessionEndReason_SESSION_END_REASON_UNSPECIFIED {
		s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_SessionEnded{
			SessionEnded: &computerv1alpha1.SessionEnded{Reason: reason},
		}}, "")
	}
	s.ended = true
	delete(c.sessions, s)
	s.cancel()
	s.reason = reason
	if s.drop != nil {
		c.linger(s)
	}
	// The media connection has no last message to take, and one that stayed to be flushed would be
	// counted by no bound.
	if s.media != nil && s.media.drop != nil {
		go s.media.drop()
	}
}

func (s *Session) expire() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch left := time.Until(s.until); {
	case s.ended:
	case left > 0:
		s.timer.Reset(left)
	default:
		s.c.end(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_NOT_RENEWED)
	}
}

// Receive waits for the next message of the control connection.
func (s *Session) Receive(ctx context.Context) (*computerv1alpha1.ControlMessage, error) {
	for {
		s.c.mu.Lock()
		if s.ended && len(s.outbox) == 0 {
			s.c.mu.Unlock()
			return nil, ErrEnded
		}
		if len(s.outbox) > 0 {
			m := s.outbox[0].msg
			s.outbox = s.outbox[1:]
			s.unread -= proto.Size(m)
			s.c.mu.Unlock()
			return m, nil
		}
		s.c.mu.Unlock()
		select {
		case <-s.ready:
		case <-s.ctx.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// push queues m. A client that does not read ends its session (CC-42).
func (s *Session) push(m *computerv1alpha1.ControlMessage, latest string) {
	if s.ended {
		return
	}
	if latest != "" {
		s.outbox = slices.DeleteFunc(s.outbox, func(o outgoing) bool {
			if o.latest != latest {
				return false
			}
			s.unread -= proto.Size(o.msg)
			return true
		})
	}
	s.outbox = append(s.outbox, outgoing{msg: m, latest: latest})
	s.unread += proto.Size(m)
	if s.unread > unreadBytes {
		s.c.end(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_UNSPECIFIED)
		return
	}
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (s *Session) welcome() *computerv1alpha1.Welcome {
	return &computerv1alpha1.Welcome{
		Session: s.id, MediaToken: s.mediaToken, Epoch: s.epoch, State: s.c.state(), NowNs: s.c.nowNS(), Nonce: s.nonce,
		SessionTtl: durationpb.New(sessionTTL),
	}
}

// ofComputer is the stream and the source of what is about no lease.
const ofComputer = "computer"

// event sends an event on stream; guest says the guest's word about a process is all there is for it
// (CC-14).
func (s *Session) event(stream string, guest bool, e *computerv1alpha1.ControlEvent, latest string) {
	s.sequences[stream]++
	e.Header = s.c.header(stream, s.sequences[stream], guest)
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Event{Event: e}}, latest)
}

// says is who tells an event of a device: the guest, at a time of its own clock where at is one, or
// the host.
type says struct {
	guest bool
	at    uint64
}

// leaseEvent sends an event of the device l is on.
func (s *Session) leaseEvent(l *lease, by says, e *computerv1alpha1.ControlEvent, latest string, causes ...*computerv1alpha1.Cause) {
	s.sequences[l.id]++
	e.Header = s.c.deviceHeader(l, s.sequences[l.id], by, causes)
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Event{Event: e}}, latest)
}

func (c *Computer) deviceHeader(l *lease, sequence uint64, by says, causes []*computerv1alpha1.Cause) *computerv1alpha1.EventHeader {
	h := c.header(l.id, sequence, false)
	h.Source, h.Causes = l.capability, causes
	if by.guest {
		h.Trust = computerv1alpha1.Trust_TRUST_GUEST
	}
	if by.at != 0 {
		h.HappenedNs, h.HappenedClock = by.at, computerv1alpha1.Clock_CLOCK_GUEST
	}
	return h
}

func (c *Computer) header(stream string, sequence uint64, guest bool) *computerv1alpha1.EventHeader {
	now := c.nowNS()
	h := &computerv1alpha1.EventHeader{
		Stream: stream, Sequence: sequence, HappenedNs: now, HappenedClock: computerv1alpha1.Clock_CLOCK_COMPUTER,
		ArrivedNs: now, Generation: c.state().GetGeneration(), Source: ofComputer, Trust: computerv1alpha1.Trust_TRUST_HOST,
	}
	if guest {
		h.Source, h.Trust = computerapi.CapabilityProcess, computerv1alpha1.Trust_TRUST_GUEST
	}
	return h
}

func (s *Session) answer(id uint64, a *computerv1alpha1.Answer) {
	if s.ended {
		return
	}
	delete(s.waiting, id)
	a.Id = id
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Answer{Answer: a}}, "")
}

func (s *Session) refuse(id uint64, reason computerv1alpha1.RefusalReason, detail string) {
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Refusal{
		Refusal: &computerv1alpha1.Refusal{Reason: reason, Detail: detail},
	}})
}

// needsCredential answers whether req may not be asked once the credential expired: what ends
// something is still done (CC-45).
func needsCredential(req *computerv1alpha1.ControlRequest) bool {
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Renew, *computerv1alpha1.ControlRequest_Cancel, *computerv1alpha1.ControlRequest_ReleaseLease:
		return false
	case *computerv1alpha1.ControlRequest_Halt:
		return r.Halt.GetScope() != computerv1alpha1.Scope_SCOPE_SESSION
	}
	return true
}

// lapsed answers whether req may no longer be asked; nil is a request of the media connection.
func (s *Session) lapsed(req *computerv1alpha1.ControlRequest) bool {
	return needsCredential(req) && !s.principal.Expires.IsZero() && !time.Now().Before(s.principal.Expires)
}

// Handle takes one request. A halt of the session is done before Handle returns, and one of the
// computer as soon as the policy answers, whatever waits; anything else waits its turn. It answers
// false when the connection is to be closed.
func (s *Session) Handle(req *computerv1alpha1.ControlRequest) bool {
	id := req.GetId()
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.ended || id == 0 {
		return false
	}
	if s.waiting[id] {
		s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Answer{Answer: &computerv1alpha1.Answer{
			Id: id, Answer: &computerv1alpha1.Answer_Refusal{Refusal: &computerv1alpha1.Refusal{
				Reason: computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, Detail: "a request that waits has this id",
			}},
		}}}, "")
		return true
	}
	// A client that says what this computer does not know is not taken to have meant less (CC-2).
	if wire.UnknownField(req) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, "")
		return true
	}
	if s.lapsed(req) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
		return true
	}
	if halt := req.GetHalt(); halt != nil {
		if halt.GetScope() == computerv1alpha1.Scope_SCOPE_SESSION {
			s.halts++
		}
		s.waiting[id] = true
		s.halt(id, halt)
		return true
	}
	q := queued{req: req, halts: s.halts}
	if req.GetResume() != nil {
		q.arrivals, q.after = s.c.arrivals, s.haltsDone
	}
	select {
	case s.requests <- q:
		s.waiting[id] = true
	default:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many requests wait")
	}
	return true
}

// work does the queued requests in the order they came.
func (s *Session) work() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case q := <-s.requests:
			s.do(q)
		}
	}
}

func (s *Session) do(q queued) {
	id := q.req.GetId()
	s.c.mu.Lock()
	// The credential can have expired while the request waited.
	if s.lapsed(q.req) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
		s.c.mu.Unlock()
		return
	}
	s.c.mu.Unlock()
	switch r := q.req.GetRequest().(type) {
	case *computerv1alpha1.ControlRequest_Acquire:
		s.acquire(id, r.Acquire)
	case *computerv1alpha1.ControlRequest_Renew:
		s.renew(id, r.Renew)
	case *computerv1alpha1.ControlRequest_ReleaseLease:
		s.release(id, r.ReleaseLease.GetLease())
	case *computerv1alpha1.ControlRequest_SetReaders:
		s.setReaders(id, r.SetReaders)
	case *computerv1alpha1.ControlRequest_Act:
		s.act(id, r.Act)
	case *computerv1alpha1.ControlRequest_Cancel:
		s.cancelAct(id, r.Cancel.GetKey())
	case *computerv1alpha1.ControlRequest_Resume:
		s.resume(r.Resume, q)
	case *computerv1alpha1.ControlRequest_StartProcess:
		s.startProcess(id, r.StartProcess)
	case *computerv1alpha1.ControlRequest_AttachProcess:
		s.attachProcess(id, r.AttachProcess)
	case *computerv1alpha1.ControlRequest_SignalProcess:
		s.signalProcess(id, r.SignalProcess)
	case *computerv1alpha1.ControlRequest_ListProcesses:
		s.listProcesses(id, r.ListProcesses)
	default:
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		if q.req.GetRequest() == nil {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the request is empty")
			return
		}
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "")
	}
}

package session

import (
	"context"
	"errors"
	"os"
	"slices"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// outputPiece is the most bytes of output one message carries.
	outputPiece = 64 << 10
	// mediaQueue is how many messages wait for the media connection. A read waits while it is full,
	// and the command does not.
	mediaQueue = 16
)

// Media is a session's media connection. Its binding opens it with the session's MediaToken, calls
// Handle from one goroutine and Receive from another, and Close when the connection ends.
type Media struct {
	s      *Session
	ctx    context.Context
	cancel context.CancelFunc
	drop   func()
	out    chan *computerv1alpha1.MediaMessage
	// wake has Receive look at what next answers.
	wake chan struct{}
	// opened is true once the first message was received, and is Receive's own.
	opened bool

	// What follows is guarded by s.c.mu.

	// reads is the read of each process, which a later one replaces.
	reads map[string]context.CancelFunc
	// taken is how far each process took the input, not yet told: only the latest is kept, so that a
	// client that does not read holds up no one's input.
	taken     map[string]uint64
	sequences map[string]uint64
	// given are the pools the client was given and not told to be closed, by their ids, and held the
	// slots it has not given back.
	given map[uint64]bool
	held  map[slot]bool
}

// OpenMedia makes the session's media connection, in place of one it had (CC-6).
func (s *Session) OpenMedia() (*Media, error) { return s.openMedia(nil) }

// openMedia is OpenMedia for a binding, whose drop closes the connection. One that is replaced, or
// whose session ends, is dropped at once, so that a client that does not read keeps no connection
// open beside the one of each session.
func (s *Session) openMedia(drop func()) (*Media, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.ended {
		return nil, ErrEnded
	}
	if s.media != nil {
		s.media.cancel()
		if s.media.drop != nil {
			go s.media.drop()
		}
		for at := range s.media.held {
			if l := s.leaseOf(at.pool); l != nil {
				l.monitor().driven.Release(at.pool, at.slot)
			}
		}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	m := &Media{
		s: s, ctx: ctx, cancel: cancel, out: make(chan *computerv1alpha1.MediaMessage, mediaQueue), wake: make(chan struct{}, 1),
		drop: drop, reads: map[string]context.CancelFunc{}, taken: map[string]uint64{}, sequences: map[string]uint64{},
		given: map[uint64]bool{}, held: map[slot]bool{},
	}
	s.media = m
	for _, l := range s.leases {
		if l.watch != nil {
			l.watch.anew()
		}
	}
	m.look()
	return m, nil
}

// Close ends the connection. It ends no lease and no process.
func (m *Media) Close() { m.cancel() }

// Receive waits for the next message of the media connection. A pool's comes with its file, which the
// caller closes.
func (m *Media) Receive(ctx context.Context) (*computerv1alpha1.MediaMessage, *os.File, error) {
	if !m.opened {
		m.opened = true
		return &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaOpened{MediaOpened: &computerv1alpha1.MediaOpened{}}}, nil, nil
	}
	for {
		if m.ctx.Err() != nil {
			return nil, nil, ErrEnded
		}
		select {
		case msg := <-m.out:
			if m.stamp(msg.GetEvent()) {
				return msg, nil, nil
			}
		case <-m.wake:
			if msg, file := m.next(); msg != nil {
				return msg, file, nil
			}
		case <-m.ctx.Done():
			return nil, nil, ErrEnded
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// stamp numbers an event as it leaves, and answers false for one whose lease ended while it waited.
func (m *Media) stamp(e *computerv1alpha1.MediaEvent) bool {
	if e == nil {
		return true
	}
	m.s.c.mu.Lock()
	defer m.s.c.mu.Unlock()
	stream := e.GetHeader().GetStream()
	if m.s.leases[stream] == nil {
		return false
	}
	m.sequences[stream]++
	e.Header.Sequence = m.sequences[stream]
	return true
}

// next answers one of what waits besides out, or nil: how far an input was taken, or what a watch has.
func (m *Media) next() (*computerv1alpha1.MediaMessage, *os.File) {
	m.s.c.mu.Lock()
	defer m.s.c.mu.Unlock()
	msg, file := m.taking(), (*os.File)(nil)
	// One that was replaced meanwhile would keep the slot of a picture for ever.
	if msg == nil && !m.s.ended && m.s.media == m {
		msg, file = m.watched()
	}
	if msg != nil {
		m.look() // There may be more.
	}
	return msg, file
}

func (m *Media) taking() *computerv1alpha1.MediaMessage {
	for process, offset := range m.taken {
		delete(m.taken, process)
		return &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_ProcessInputTaken{
			ProcessInputTaken: &computerv1alpha1.ProcessInputTaken{Process: process, Offset: offset},
		}}
	}
	return nil
}

// look has Receive look at what next answers. A session with no media connection has nil.
func (m *Media) look() {
	if m == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Media) send(msg *computerv1alpha1.MediaMessage) error {
	select {
	case m.out <- msg:
		return nil
	case <-m.ctx.Done():
		return ErrEnded
	}
}

func (m *Media) refuse(id uint64, r *computerv1alpha1.Refusal) {
	// A connection that is over takes no answer.
	_ = m.send(&computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaRefused{
		MediaRefused: &computerv1alpha1.MediaRefused{Id: id, Refusal: r},
	}})
}

// Handle takes one request. It waits while the client does not read.
func (m *Media) Handle(req *computerv1alpha1.MediaRequest) {
	m.s.c.mu.Lock()
	var refused *computerv1alpha1.Refusal
	if wire.UnknownField(req) {
		m.s.c.mu.Unlock()
		m.refuse(req.GetId(), refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, ""))
		return
	}
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.MediaRequest_ReadProcess:
		refused = m.read(req.GetId(), r.ReadProcess)
	case *computerv1alpha1.MediaRequest_ProcessInput:
		if m.s.lapsed(nil) {
			refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
			break
		}
		refused = m.input(r.ProcessInput)
	case *computerv1alpha1.MediaRequest_MicrophoneSound:
		if m.s.lapsed(nil) {
			refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
			break
		}
		refused = m.speaks(r.MicrophoneSound)
	case *computerv1alpha1.MediaRequest_ReleaseSlot:
		refused = m.release(r.ReleaseSlot)
	default:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "")
	}
	m.s.c.mu.Unlock()
	if refused != nil {
		m.refuse(req.GetId(), refused)
	}
}

func (m *Media) read(id uint64, r *computerv1alpha1.ReadProcess) *computerv1alpha1.Refusal {
	s := m.s
	if s.lapsed(nil) {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, "")
	}
	l, refused := s.processLease(r.GetLease())
	if refused != nil {
		return refused
	}
	p := s.procs[r.GetProcess()]
	switch {
	case p == nil:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process")
	case r.GetOffset() < s.c.earliest(p):
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, "the output is no longer kept")
		refused.EarliestOffset = s.c.earliest(p)
		return refused
	case r.GetOffset() > p.next && (!p.restored || p.end != nil):
		return notThatLong()
	}
	if cancel := m.reads[p.ref.ID]; cancel != nil {
		cancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.reads[p.ref.ID] = cancel
	go m.output(ctx, id, l, p, r.GetOffset())
	return nil
}

var errLeaseOver = errors.New("the lease of the read is over")

func notThatLong() *computerv1alpha1.Refusal {
	return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the output is not that long")
}

// output sends the process's output from offset until its end, for as long as l lasts, for the request
// id.
func (m *Media) output(ctx context.Context, id uint64, l *lease, p *process, from uint64) {
	c := m.s.c
	send := func(offset uint64, output computerv1alpha1.Output, data []byte) error {
		for len(data) > 0 {
			piece := data[:min(len(data), outputPiece)]
			c.mu.Lock()
			held := m.s.leases[l.id] == l
			p.next = max(p.next, offset+uint64(len(piece)))
			header := c.header(l.id, 0, true)
			c.mu.Unlock()
			if !held {
				return errLeaseOver
			}
			msg := &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_Event{Event: &computerv1alpha1.MediaEvent{
				Header: header,
				Event: &computerv1alpha1.MediaEvent_ProcessOutput{ProcessOutput: &computerv1alpha1.ProcessOutput{
					Process: p.ref.ID, Offset: offset, Output: output, Data: piece,
				}},
			}}}
			select {
			case m.out <- msg:
			case <-ctx.Done():
				return ctx.Err()
			}
			offset += uint64(len(piece))
			data = data[len(piece):]
			from = offset
		}
		return nil
	}
	for ctx.Err() == nil {
		_, err := c.processes.Output(ctx, p.ref, from, send)
		if lost, ok := errors.AsType[*NotKeptError](err); ok {
			// The client was slow: the offset of the next piece shows the gap (CC-37).
			from = lost.Earliest
			continue
		}
		if err == nil || errors.Is(err, errLeaseOver) || errors.Is(err, ErrNoProcess) {
			return
		}
		c.mu.Lock()
		beyond := p.end != nil && from > p.next
		c.mu.Unlock()
		if beyond {
			// What was read before a restart was not known when the read was taken.
			m.refuse(id, notThatLong())
			return
		}
		c.again(ctx, err)
	}
}

// input takes a piece of a process's input (CC-38).
func (m *Media) input(r *computerv1alpha1.ProcessInput) *computerv1alpha1.Refusal {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	s := m.s
	l, refused := s.processLease(r.GetLease())
	if refused != nil {
		return refused
	}
	p := s.procs[r.GetProcess()]
	if p == nil || p.end != nil {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process, or it ended")
	}
	if s.stops(l, r.GetEpoch()) {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	}
	end := r.GetOffset() + uint64(len(r.GetData()))
	switch {
	case !p.takesInput:
		return refusal(invalid, "the process takes no input")
	case p.inputUnknown:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "the input taken is not known yet")
	case r.GetOffset() > p.sent:
		return refusal(invalid, "the piece leaves a gap")
	case p.inputEnded() && end > p.sent:
		return refusal(invalid, "the input ended")
	case end > p.taken+inputWindow:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "the piece goes beyond the window")
	}
	ends := r.GetEnd() && !p.inputEnded()
	if end > p.sent || ends {
		piece := &inputPiece{by: s, role: l.role, end: ends}
		if end > p.sent {
			piece.data = slices.Clone(r.GetData()[p.sent-r.GetOffset():])
			p.sent = end
		}
		p.input = append(p.input, piece)
	}
	p.writer = s
	if !p.writing && len(p.input) > 0 {
		p.writing = true
		go s.c.write(p)
	}
	return nil
}

// write gives the command what waits of its input, and tells its writer how far it was taken.
func (c *Computer) write(p *process) {
	for {
		c.mu.Lock()
		p.settle()
		var data []byte
		closing, offset := false, p.taken
		for _, i := range p.input {
			data, closing = append(data, i.data...), closing || i.end
		}
		if p.end != nil || (len(data) == 0 && !closing) {
			p.writing = false
			c.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(c.ctx)
		p.stopWrite = cancel
		c.mu.Unlock()
		taken, err := c.processes.WriteInput(ctx, p.ref, offset, data, closing)
		dropped := ctx.Err() != nil && c.ctx.Err() == nil
		cancel()

		c.mu.Lock()
		p.stopWrite = nil
		// The writer is told after each write, also one that only ended the input.
		if err == nil || taken > p.taken {
			p.consume(max(taken, p.taken) - p.taken)
			p.taken = max(taken, p.taken)
			if m := p.writer.media; m != nil {
				m.taken[p.ref.ID] = p.taken
				m.look()
			}
		}
		if err == nil && closing && taken == offset+uint64(len(data)) {
			p.endTaken, p.input = true, nil
		}
		p.settle()
		c.mu.Unlock()
		if err != nil && !dropped {
			if c.again(c.ctx, err); c.ctx.Err() != nil {
				return
			}
		}
	}
}

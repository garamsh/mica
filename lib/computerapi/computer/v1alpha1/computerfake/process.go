package computerfake

import (
	"bytes"
	"path"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// process is a command a session started. It outlives the session when it was asked to.
type process struct {
	c     *Computer
	id    string
	owner Caller
	start *computerv1alpha1.StartProcess
	prog  *program
	// lease is the one it was started under, and leases those each session reaches it by.
	lease     *lease
	endOfLife computerv1alpha1.EndOfLife
	// role is the one it was started in, which outlives the session.
	role   computerv1alpha1.Role
	leases map[*session]*lease
	killAt time.Time
	// stopsAtWake says that it was to end while the computer slept.
	stopsAtWake bool
	end         *computerv1alpha1.ProcessEnd
	ended       time.Time

	// base is the offset of the first piece that is kept, and next of the next byte.
	pieces     []piece
	base, next uint64
	// sent is how much of the input came, and taken how much of it the command took.
	sent, taken uint64
	closed      bool
}

type piece struct {
	offset uint64
	output computerv1alpha1.Output
	data   []byte
}

func (p *process) write(output computerv1alpha1.Output, data []byte) {
	for len(data) > 0 {
		n := min(len(data), outputPiece)
		p.pieces = append(p.pieces, piece{p.next, output, data[:n]})
		p.next += uint64(n)
		data = data[n:]
	}
	for len(p.pieces) > 1 && p.next-p.pieces[1].offset >= keptOutputBytes {
		p.pieces = p.pieces[1:]
		p.base = p.pieces[0].offset
	}
	p.c.changed.Broadcast()
}

// from answers at most size bytes that are kept from offset on, all of one output.
func (p *process) from(offset uint64, size int) ([]byte, computerv1alpha1.Output) {
	for _, piece := range p.pieces {
		if end := piece.offset + uint64(len(piece.data)); offset < end {
			data := piece.data[offset-piece.offset:]
			return data[:min(len(data), size)], piece.output
		}
	}
	return nil, 0
}

func (p *process) done(end *computerv1alpha1.ProcessEnd) {
	end.EndOffset = p.next
	p.end, p.ended, p.killAt = end, time.Now(), time.Time{}
	for s, l := range p.leases {
		if s.leases[l.id] == l {
			s.leaseEvent(l, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ProcessEnded{ProcessEnded: &computerv1alpha1.ProcessEnded{Process: p.id, End: end}}}, true, "")
		}
	}
	p.c.changed.Broadcast()
}

// stop ends the process's group: SIGTERM now, or when the computer wakes, and SIGKILL when that did
// not do.
func (p *process) stop() {
	if p.c.power != computerv1alpha1.Power_POWER_RUNNING && !p.c.faults[faultEndsTheSleeping] {
		p.stopsAtWake = true
		return
	}
	if p.end == nil && p.killAt.IsZero() {
		p.killAt = time.Now().Add(killGrace)
		p.prog.signal(sigTerm)
	}
}

func (p *process) status() *computerv1alpha1.Answer {
	return &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Process{Process: &computerv1alpha1.ProcessStatus{
		Process: p.id, EarliestOffset: p.base, NextOffset: p.next, InputOffset: p.sent, InputWindow: inputWindow, InputTaken: p.taken, End: p.end, Key: p.start.GetKey(),
	}}}
}

// processLease answers the lease on processes that id names, or refuses.
func (s *session) processLease(id string) (*lease, *computerv1alpha1.Refusal) {
	l := s.leases[id]
	if l == nil {
		return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
	}
	if l.capability != computerapi.CapabilityProcess {
		return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the lease is not on processes")
	}
	return l, nil
}

// halts answers whether a halt stops what is done under l with the epoch a request names.
func (s *session) halts(l *lease, epoch uint64) bool {
	return s.halted || epoch != s.epoch || (s.c.haltedBy != 0 && l.role == agent)
}

func (c *Computer) startProcess(s *session, id uint64, r *computerv1alpha1.StartProcess) {
	no := func(reason computerv1alpha1.RefusalReason, why string) { s.refuse(id, reason, why) }
	l, refused := s.processLease(r.GetLease())
	if refused != nil {
		no(refused.GetReason(), refused.GetDetail())
		return
	}
	life := r.GetEndOfLife()
	switch {
	case r.GetKey() == "" || len(r.GetKey()) > maxKeyBytes || len(r.GetCommand()) == 0 || r.GetCommand()[0] == "":
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "key, at most 128 bytes, and command are required")
		return
	case life != computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE && life != computerv1alpha1.EndOfLife_END_OF_LIFE_ITSELF:
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "end_of_life is required")
		return
	case r.GetWorkingDir() != "" && !path.IsAbs(r.GetWorkingDir()):
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "working_dir is not absolute")
		return
	}
	for _, p := range c.procs {
		if p.start.GetKey() != r.GetKey() || !p.owner.same(s.caller) || c.faults[faultStartsAKeyTwice] {
			continue
		}
		if !sameStart(p.start, r) {
			no(computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, "")
			return
		}
		c.reach(s, l, p)
		s.answer(id, p.status())
		return
	}
	epoch, role := r.GetEpoch(), c.haltedBy
	if c.faults[faultStartsWithAnOldEpoch] {
		epoch = s.epoch
	}
	if c.faults[faultHaltedComputerStarts] {
		role = 0
	}
	if s.halted || epoch != s.epoch || (role != 0 && l.role == agent) {
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
		return
	}
	if c.power != computerv1alpha1.Power_POWER_RUNNING && !c.faults[faultStartsAsleep] {
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
		return
	}
	own, ofRole := 0, 0
	for _, p := range c.procs {
		if p.end != nil {
			continue
		}
		sameRole := p.role == l.role
		if (p.owner.same(s.caller) || c.faults[faultCountsEverybodysProcesses]) && (sameRole || c.faults[faultCountsBothRolesTogether]) {
			own++
		}
		if sameRole || c.faults[faultAgentsTakeAPersonsRoom] {
			ofRole++
		}
	}
	if (own >= maxProcesses || ofRole >= maxRoleProcesses) && !c.faults[faultBoundsNothing] {
		no(computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many processes run")
		return
	}
	p := &process{
		c: c, id: "process-" + strconv.FormatUint(c.next(), 10), owner: s.caller, start: proto.CloneOf(r),
		lease: l, endOfLife: life, role: l.role, leases: map[*session]*lease{}, closed: !r.GetTakesInput(),
	}
	p.prog = &program{write: p.write, done: p.done}
	c.procs[p.id] = p
	// The answer goes before the end of a command that ends at once.
	s.answer(id, p.status())
	c.reach(s, l, p)
	p.prog.start(r.GetCommand(), r.GetEnv())
	if p.closed {
		p.prog.eof()
	}
}

// reach lets a session signal, read and write a process under l.
func (c *Computer) reach(s *session, l *lease, p *process) {
	s.procs[p.id] = p
	p.leases[s] = l
}

func (c *Computer) attachProcess(s *session, id uint64, r *computerv1alpha1.AttachProcess) {
	l, refused := s.processLease(r.GetLease())
	if refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	if r.GetId() == "" && r.GetKey() == "" {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the process is required")
		return
	}
	for _, p := range c.procs {
		if (p.id == r.GetId() || p.start.GetKey() == r.GetKey()) && (p.owner.same(s.caller) || c.faults[faultShowsOthersProcesses]) {
			c.reach(s, l, p)
			s.answer(id, p.status())
			return
		}
	}
	s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process")
}

func (c *Computer) listProcesses(s *session, id uint64, r *computerv1alpha1.ListProcesses) {
	if _, refused := s.processLease(r.GetLease()); refused != nil && !c.faults[faultListNeedsNoLease] {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	list := &computerv1alpha1.ProcessList{}
	for _, p := range c.procs {
		if p.owner.same(s.caller) || c.faults[faultShowsOthersProcesses] {
			list.Processes = append(list.Processes, p.status().GetProcess())
		}
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Processes{Processes: list}})
}

func (c *Computer) signalProcess(s *session, id uint64, r *computerv1alpha1.SignalProcess) {
	l, refused := s.processLease(r.GetLease())
	if refused != nil && c.faults[faultSignalNeedsNoLease] {
		l, refused = &lease{}, nil
	}
	p := s.procs[r.GetProcess()]
	switch {
	case refused != nil:
	case p == nil || p.end != nil:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process, or it ended")
	case s.halts(l, s.epoch) && !c.faults[faultSignalsUnderAHalt]:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	case r.GetSignal() < 1 || r.GetSignal() > 64:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "no such signal")
	}
	if refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_SignalSent{SignalSent: &computerv1alpha1.SignalSent{}}})
	p.prog.signal(r.GetSignal())
}

func (c *Computer) readProcess(s *session, r *computerv1alpha1.ReadProcess) *computerv1alpha1.Refusal {
	l, refused := s.processLease(r.GetLease())
	if refused != nil && c.faults[faultReadNeedsNoLease] {
		l, refused = &lease{}, nil
	}
	if refused != nil {
		return refused
	}
	p := s.procs[r.GetProcess()]
	if c.faults[faultReadsOthersProcesses] {
		p = c.procs[r.GetProcess()]
	}
	switch {
	case p == nil:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process")
	case r.GetOffset() < p.base:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, "the output is no longer kept")
		refused.EarliestOffset = p.base
		return refused
	case r.GetOffset() > p.next:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the output is not that long")
	}
	s.readers[p.id] = &reader{p: p, lease: l, offset: r.GetOffset()}
	return nil
}

func (c *Computer) takeInput(s *session, r *computerv1alpha1.ProcessInput) *computerv1alpha1.Refusal {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	l, refused := s.processLease(r.GetLease())
	if refused != nil && c.faults[faultInputNeedsNoLease] {
		l, refused = &lease{}, nil
	}
	epoch := r.GetEpoch()
	if c.faults[faultInputOfAnOldEpoch] {
		epoch = s.epoch
	}
	if refused != nil {
		return refused
	}
	p := s.procs[r.GetProcess()]
	if c.faults[faultWritesToOthersProcesses] {
		p = c.procs[r.GetProcess()]
	}
	if p == nil || p.end != nil {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process, or it ended")
	}
	if s.halts(l, epoch) && !c.faults[faultInputUnderAHalt] {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	}
	end := r.GetOffset() + uint64(len(r.GetData()))
	switch {
	case !p.start.GetTakesInput():
		return refusal(invalid, "the process takes no input")
	case r.GetOffset() > p.sent:
		return refusal(invalid, "the piece leaves a gap")
	case p.closed && end > p.sent:
		return refusal(invalid, "the input ended")
	case end > p.taken+inputWindow:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "the piece goes beyond the window")
	}
	data := r.GetData()
	if !c.faults[faultWritesInputTwice] {
		data = data[min(p.sent-r.GetOffset(), uint64(len(data))):]
	}
	p.sent = max(p.sent, end)
	if p.prog.takesInput() {
		if len(data) > 0 {
			p.prog.input(data)
		}
		p.taken = p.sent
		s.mediaOut = append(s.mediaOut, mediaOut{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_ProcessInputTaken{ProcessInputTaken: &computerv1alpha1.ProcessInputTaken{Process: p.id, Offset: p.taken}}}})
	}
	if r.GetEnd() && !p.closed {
		p.closed = true
		p.prog.eof()
	}
	return nil
}

// sameStart answers whether two starts ask for the same thing.
func sameStart(a, b *computerv1alpha1.StartProcess) bool {
	strip := func(m *computerv1alpha1.StartProcess) []byte {
		m = proto.CloneOf(m)
		m.Lease, m.Epoch = "", 0
		data, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil {
			return nil
		}
		return data
	}
	return bytes.Equal(strip(a), strip(b))
}

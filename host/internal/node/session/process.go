package session

import (
	"context"
	"errors"
	"path"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// The errors of Processes that the contract tells a client.
var (
	// ErrAsleep is a start on a computer that sleeps.
	ErrAsleep = errors.New("the computer sleeps")
	// ErrTooMany is a start past the commands the computer can run at once.
	ErrTooMany = errors.New("the computer runs as many commands as it can")
	// ErrUnsupported is a start on a computer whose guest cannot signal a command's whole group.
	ErrUnsupported = errors.New("the computer cannot run a process")
)

// NotKeptError is a read of output from before what is kept.
type NotKeptError struct {
	// Earliest is the earliest offset that is kept.
	Earliest uint64
}

func (e *NotKeptError) Error() string {
	return "the output before offset " + strconv.FormatUint(e.Earliest, 10) + " is no longer kept"
}

// ProcessRef names one command of the computer.
type ProcessRef struct {
	ID        string
	Container string
}

// Processes runs the commands of the computer's sessions.
type Processes interface {
	// Start starts the command of spec in a process group of its own.
	Start(ctx context.Context, ref ProcessRef, spec *computerv1alpha1.StartProcess) error
	// Signal sends the signal of this number to the command's whole group.
	Signal(ctx context.Context, ref ProcessRef, signal int32) error
	// WriteInput writes data that begins at offset of the whole input, and ends the input after it if
	// end is true. It waits until the command took it, and answers the offset taken up to.
	WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error)
	// Output calls fn with each piece of output from offset on until the command ends, and answers how
	// it ended. A *NotKeptError says the output at from is gone.
	Output(ctx context.Context, ref ProcessRef, from uint64, fn func(offset uint64, output computerv1alpha1.Output, data []byte) error) (*computerv1alpha1.ProcessEnd, error)
	// KeptBytes is how much of a command's newest output is kept.
	KeptBytes() uint64
}

// Running commands and ended ones that are kept are counted for each role on its own, so agents
// neither take a person's room nor push out what a person ran.
const (
	runningPerRole = 64
	endedPerRole   = 64
	keptEnded      = 10 * time.Minute
	maxKeyBytes    = 128
	inputWindow    = 64 << 10
)

const (
	sigKill = 9
	sigTerm = 15
	// killGrace is how long after SIGTERM a halted group is sent SIGKILL.
	killGrace = 5 * time.Second
	// retry is how long after a failed call to Processes it is made again.
	retry = time.Second
)

// process is a command a session started. It outlives the session when it was asked to.
type process struct {
	ref   ProcessRef
	owner caller
	start *computerv1alpha1.StartProcess
	// role is the one it was started in, which outlives the session (CC-27).
	role computerv1alpha1.Role
	// lease is the one it was started under.
	lease *lease

	// What follows is guarded by c.mu.

	// started is true once Processes has the command.
	started  bool
	stopping bool
	end      *computerv1alpha1.ProcessEnd
	ended    time.Time
	// next is the offset of the next byte of output.
	next uint64
	// sent is how much of the input came and taken how much of it the command took; pending is what
	// lies between, not yet given to the command.
	sent, taken uint64
	pending     []byte
	// closed says the input ends at sent, and writing that a goroutine gives it to the command.
	closed, writing bool
	// writer is the session that sent the latest input.
	writer *Session
	// reached are the sessions that may signal, read and write the process, each with the lease it
	// does so under.
	reached map[*Session]*lease
}

func (c *Computer) status(p *process) *computerv1alpha1.ProcessStatus {
	return &computerv1alpha1.ProcessStatus{
		Process: p.ref.ID, EarliestOffset: c.earliest(p), NextOffset: p.next, InputOffset: p.sent,
		InputWindow: inputWindow, InputTaken: p.taken, End: p.end, Key: p.start.GetKey(),
	}
}

func (c *Computer) earliest(p *process) uint64 {
	return p.next - min(p.next, c.processes.KeptBytes())
}

func (s *Session) answerStatus(id uint64, p *process) {
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Process{Process: s.c.status(p)}})
}

// processLease answers the lease on processes that name names, or why there is none.
func (s *Session) processLease(name string) (*lease, *computerv1alpha1.Refusal) {
	l := s.leases[name]
	if l == nil {
		return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
	}
	return l, nil
}

func refusal(reason computerv1alpha1.RefusalReason, detail string) *computerv1alpha1.Refusal {
	return &computerv1alpha1.Refusal{Reason: reason, Detail: detail}
}

// stops answers whether a halt stops what is done under l with the epoch a request names.
func (s *Session) stops(l *lease, epoch uint64) bool {
	return s.halted || epoch != s.epoch || (s.c.haltedBy != 0 && l.role == roleAgent)
}

// sameStart answers whether two starts ask for the same thing (CC-35).
func sameStart(a, b *computerv1alpha1.StartProcess) bool {
	strip := func(m *computerv1alpha1.StartProcess) *computerv1alpha1.StartProcess {
		m = proto.CloneOf(m)
		m.Lease, m.Epoch = "", 0
		return m
	}
	return proto.Equal(strip(a), strip(b))
}

func checkStart(r *computerv1alpha1.StartProcess) string {
	life := r.GetEndOfLife()
	switch {
	case r.GetKey() == "" || len(r.GetKey()) > maxKeyBytes:
		return "a key of at most 128 bytes is required"
	case len(r.GetCommand()) == 0 || r.GetCommand()[0] == "":
		return "command is required"
	case life != computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE && life != computerv1alpha1.EndOfLife_END_OF_LIFE_ITSELF:
		return "end_of_life is required"
	case r.GetWorkingDir() != "" && !path.IsAbs(r.GetWorkingDir()):
		return "working_dir is not absolute"
	}
	return ""
}

func (s *Session) startProcess(id uint64, r *computerv1alpha1.StartProcess) {
	p := s.newProcess(id, r)
	if p == nil {
		return
	}
	// The computer's context, not the session's: a session that ends here leaves the command known.
	err := s.c.processes.Start(s.c.ctx, p.ref, p.start)

	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if refused := startRefusal(err); refused != nil {
		s.c.drop(p)
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	s.answerStatus(id, p)
	if err != nil {
		s.c.finish(p, &computerv1alpha1.ProcessEnd{Code: 127, Reason: "the command did not start"})
		return
	}
	p.started = true
	// A halt, or the end of its lease, came while it started.
	if p.stopping {
		go s.c.kill(p, sigTerm)
	}
	go s.c.follow(p)
}

// startRefusal is the refusal of a start that failed with err, or nil when the failure is an end of
// the process.
func startRefusal(err error) *computerv1alpha1.Refusal {
	switch {
	case errors.Is(err, ErrAsleep):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
	case errors.Is(err, ErrTooMany):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many processes run")
	case errors.Is(err, ErrUnsupported):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the computer's guest runs no process")
	}
	return nil
}

// newProcess makes the record of a start that is to be done. It answers the request and returns nil
// when nothing is to be started.
func (s *Session) newProcess(id uint64, r *computerv1alpha1.StartProcess) *process {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	l, refused := s.processLease(r.GetLease())
	if s.ended || refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return nil
	}
	if why := checkStart(r); why != "" {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, why)
		return nil
	}
	if p := s.c.find(s.principal.caller(), "", r.GetKey()); p != nil {
		if !sameStart(p.start, r) {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, "")
			return nil
		}
		s.reach(l, p)
		s.answerStatus(id, p)
		return nil
	}
	if s.stops(l, r.GetEpoch()) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
		return nil
	}
	running := 0
	for _, p := range s.c.procs {
		if p.end == nil && p.role == l.role {
			running++
		}
	}
	if running >= runningPerRole {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many processes run")
		return nil
	}
	s.c.last++
	p := &process{
		ref:   ProcessRef{ID: "process-" + s.c.id + "-" + strconv.FormatUint(s.c.last, 10), Container: r.GetContainer()},
		owner: s.principal.caller(), start: proto.CloneOf(r), role: l.role, lease: l,
		closed: !r.GetTakesInput(), reached: map[*Session]*lease{},
	}
	s.c.procs[p.ref.ID] = p
	// Reached before it starts, so that a halt of the session meanwhile ends it.
	s.reach(l, p)
	return p
}

// find answers the caller's process that has the id or the key.
func (c *Computer) find(owner caller, id, key string) *process {
	for _, p := range c.procs {
		if p.owner == owner && (p.ref.ID == id || (key != "" && p.start.GetKey() == key)) {
			return p
		}
	}
	return nil
}

func (s *Session) reach(l *lease, p *process) {
	s.procs[p.ref.ID] = p
	p.reached[s] = l
}

func (s *Session) attachProcess(id uint64, r *computerv1alpha1.AttachProcess) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	l, refused := s.processLease(r.GetLease())
	switch {
	case s.ended:
	case refused != nil:
		s.refuse(id, refused.GetReason(), refused.GetDetail())
	case r.GetId() == "" && r.GetKey() == "":
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the process is required")
	default:
		p := s.c.find(s.principal.caller(), r.GetId(), r.GetKey())
		if p == nil {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process")
			return
		}
		s.reach(l, p)
		s.answerStatus(id, p)
	}
}

func (s *Session) listProcesses(id uint64, r *computerv1alpha1.ListProcesses) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if _, refused := s.processLease(r.GetLease()); refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	list := &computerv1alpha1.ProcessList{}
	for _, p := range s.c.procs {
		if p.owner == s.principal.caller() {
			list.Processes = append(list.Processes, s.c.status(p))
		}
	}
	slices.SortFunc(list.Processes, func(a, b *computerv1alpha1.ProcessStatus) int {
		return slices.Compare([]byte(a.Process), []byte(b.Process))
	})
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Processes{Processes: list}})
}

func (s *Session) signalProcess(id uint64, r *computerv1alpha1.SignalProcess) {
	s.c.mu.Lock()
	_, refused := s.processLease(r.GetLease())
	p := s.procs[r.GetProcess()]
	switch {
	case refused != nil:
	case p == nil || p.end != nil:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process, or it ended")
	case r.GetSignal() < 1 || r.GetSignal() > 64:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "no such signal")
	}
	s.c.mu.Unlock()
	if refused == nil && s.c.processes.Signal(s.ctx, p.ref, r.GetSignal()) != nil {
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "the signal was not delivered")
	}

	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_SignalSent{SignalSent: &computerv1alpha1.SignalSent{}}})
}

// stopProcess ends the process's group: SIGTERM now, and SIGKILL when that did not do. It waits for
// neither.
func (c *Computer) stopProcess(p *process) {
	if p.end != nil || p.stopping {
		return
	}
	p.stopping = true
	// Input that still waits is not given to a process that is being ended.
	p.pending, p.sent = nil, p.taken
	if p.started {
		go c.kill(p, sigTerm)
	}
	time.AfterFunc(killGrace, func() { c.killUntilEnded(p) })
}

func (c *Computer) kill(p *process, signal int32) {
	// A failure is made good by the SIGKILL that is sent until the command ended.
	_ = c.processes.Signal(c.ctx, p.ref, signal)
}

func (c *Computer) killUntilEnded(p *process) {
	c.mu.Lock()
	over, started := p.end != nil || c.closed, p.started
	c.mu.Unlock()
	if over {
		return
	}
	if started {
		c.kill(p, sigKill)
	}
	time.AfterFunc(retry, func() { c.killUntilEnded(p) })
}

// follow reads the process's output to its end, so that the computer knows how long it is and when
// the command ends. It keeps none of it.
func (c *Computer) follow(p *process) {
	from := uint64(0)
	for {
		end, err := c.processes.Output(c.ctx, p.ref, from, func(offset uint64, _ computerv1alpha1.Output, data []byte) error {
			from = offset + uint64(len(data))
			c.mu.Lock()
			defer c.mu.Unlock()
			p.next = max(p.next, from)
			return nil
		})
		if lost, ok := errors.AsType[*NotKeptError](err); ok {
			from = lost.Earliest
			continue
		}
		if err == nil {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.finish(p, end)
			return
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// finish records how the process ended and tells who reaches it.
func (c *Computer) finish(p *process, end *computerv1alpha1.ProcessEnd) {
	end.EndOffset = p.next
	p.end, p.ended, p.pending = end, time.Now(), nil
	for s, l := range p.reached {
		if s.leases[l.id] == l {
			s.event(l.id, true, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ProcessEnded{
				ProcessEnded: &computerv1alpha1.ProcessEnded{Process: p.ref.ID, End: end},
			}}, "")
		}
	}
	c.forget(p.role)
	time.AfterFunc(keptEnded, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.drop(p)
	})
}

// forget drops the oldest ended processes of a role past those that are kept.
func (c *Computer) forget(role computerv1alpha1.Role) {
	var ended []*process
	for _, p := range c.procs {
		if p.end != nil && p.role == role {
			ended = append(ended, p)
		}
	}
	slices.SortFunc(ended, func(a, b *process) int { return a.ended.Compare(b.ended) })
	for _, p := range ended[:max(0, len(ended)-endedPerRole)] {
		c.drop(p)
	}
}

func (c *Computer) drop(p *process) {
	delete(c.procs, p.ref.ID)
	for s := range p.reached {
		delete(s.procs, p.ref.ID)
	}
}

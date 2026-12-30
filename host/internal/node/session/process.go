package session

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

// The errors of Processes. ErrAsleep, ErrTooMany, ErrUnsupported and ErrNotStarted from Start say
// that the command did not start and will not.
var (
	// ErrAsleep is a start on a computer that sleeps.
	ErrAsleep = errors.New("the computer sleeps")
	// ErrTooMany is a start past the commands the computer can run at once.
	ErrTooMany = errors.New("the computer runs as many commands as it can")
	// ErrUnsupported is a start on a computer whose guest cannot signal a command's whole group.
	ErrUnsupported = errors.New("the computer cannot run a process")
	// ErrNotStarted is a start of a command the guest could not run.
	ErrNotStarted = errors.New("the command did not start")
	// ErrNoProcess is a signal or a read of a command that does not run and will not, and whose group
	// has no process left.
	ErrNoProcess = errors.New("there is no such process")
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
	// Start starts the command of spec in a process group of its own. An error that is none of those
	// above says nothing about whether the command started. Once Start returned, ErrNoProcess from
	// Signal or Output says that it does not run and will not.
	Start(ctx context.Context, ref ProcessRef, spec *computerv1alpha1.StartProcess) error
	// Signal sends the signal of this number to the command's whole group.
	Signal(ctx context.Context, ref ProcessRef, signal int32) error
	// WriteInput writes data that begins at offset of the whole input, and ends the input after it if
	// end is true. It waits until the command took it, and answers the offset taken up to. Once ctx
	// ended it gives the command nothing more and does not end the input, and answers with the error
	// the offset taken up to by then.
	WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error)
	// Output calls fn with each piece of output from offset on until the command ends, and answers how
	// it ended. A *NotKeptError says the output at from is gone.
	Output(ctx context.Context, ref ProcessRef, from uint64, fn func(offset uint64, output computerv1alpha1.Output, data []byte) error) (*computerv1alpha1.ProcessEnd, error)
	// Adopt takes up a command an earlier run of this program asked Start for, which may not have
	// been answered.
	Adopt(ref ProcessRef)
	// InputTaken answers how much of the command's input it took, and whether the input was ended.
	InputTaken(ctx context.Context, ref ProcessRef) (taken uint64, ended bool, err error)
	// KeptBytes is how much of a command's newest output is kept.
	KeptBytes() uint64
	// MainContainer answers the name of the container a command runs in whose start names none.
	MainContainer(ctx context.Context) (string, error)
}

// Commands are counted by the pair of a caller and the role they were started in, and over all the
// callers of a role, so that what runs as an agent takes no room a person runs in (CC-42).
const (
	runningPerCaller = 64
	runningPerRole   = 2 * runningPerCaller
	endedPerCaller   = 64
	keptEnded        = 10 * time.Minute
	maxKeyBytes      = 128
	// maxContainerBytes is the longest name Kubernetes gives a container. It is saved with the process.
	maxContainerBytes = 63
	inputWindow       = 64 << 10
)

const (
	sigKill = 9
	sigTerm = 15
	sigCont = 18
	// killGrace is how long after SIGTERM a halted group is sent SIGKILL.
	killGrace = 5 * time.Second
	// retry is how long after a failed call to Processes it is made again.
	retry = time.Second
	// startTimeout and signalTimeout bound what is waited for the guest.
	startTimeout  = 30 * time.Second
	signalTimeout = 5 * time.Second
	closeTimeout  = killGrace + signalTimeout
)

// inputPiece is input that waits to be given to a command, with who sent it.
type inputPiece struct {
	data []byte
	by   *Session
	role computerv1alpha1.Role
	// end says that the input ends after data.
	end bool
	// dropped is set by a halt. The piece leaves once no write holds it.
	dropped bool
}

// process is a command a session started. It outlives the session when it was asked to.
type process struct {
	ref        ProcessRef
	owner      caller
	key        string
	endOfLife  computerv1alpha1.EndOfLife
	takesInput bool
	// digest tells whether another start under the key asks for the same thing.
	digest [sha256.Size]byte
	// role is the one it was started in, which outlives the session (CC-27).
	role computerv1alpha1.Role
	// lease is the one it was started under, and starter the session that started it.
	lease   *lease
	starter *Session
	// restored is true of a command an earlier run of this program started, whose output may be longer
	// than next until it ended.
	restored bool
	// learned is closed once inputUnknown says no more than it does then: the guest answered, the
	// command ended or the computer did. It is nil where inputUnknown never was true.
	learned chan struct{}

	// What follows is guarded by c.mu.

	// inputUnknown is true of a restored command until the guest said how much input it took.
	inputUnknown bool
	// started is true once the command may run. cancelStart ends the start under way before.
	started     bool
	cancelStart context.CancelFunc
	// stopping is true once its group is being ended, and stopped is closed when that is done.
	stopping bool
	stopped  chan struct{}
	// told is closed once the group was sent SIGTERM, or is gone. It is nil until stopping is true.
	told chan struct{}
	// gone is true once stopped is closed.
	gone bool
	// departed is true while the group is being ended in the guest that the computer departs from.
	departed bool
	end      *computerv1alpha1.ProcessEnd
	ended    time.Time
	// next is the offset of the next byte of output.
	next uint64
	// sent is how much of the input came and taken how much of it the command took; input is what
	// lies between.
	sent, taken uint64
	input       []*inputPiece
	// endTaken says the command's input was ended, and writing that a goroutine gives it input.
	endTaken, writing bool
	// writer is the session that sent the latest input.
	writer *Session
	// stopWrite ends the write that the command has not answered, and is nil when there is none.
	stopWrite context.CancelFunc
	// reached are the sessions that may signal, read and write the process, each with the lease it
	// does so under.
	reached map[*Session]*lease
}

// inputEnded answers whether the end of the input came and was not dropped.
func (p *process) inputEnded() bool {
	return p.endTaken || slices.ContainsFunc(p.input, func(i *inputPiece) bool { return i.end && !i.dropped })
}

// dropInput forgets the input that still waits and that match chooses, its end included. Where a
// write is unanswered it is stopped, and the pieces leave once it said what the command took;
// otherwise, also between a failed write and the next, they leave at once.
func (p *process) dropInput(match func(*inputPiece) bool) {
	found := false
	for _, i := range p.input {
		if !i.dropped && match(i) {
			i.dropped, found = true, true
		}
	}
	switch {
	case !found:
	case p.stopWrite != nil:
		p.stopWrite()
	default:
		p.settle()
	}
}

// settle removes the dropped pieces. What came after one moves up to where it began.
func (p *process) settle() {
	p.input = slices.DeleteFunc(p.input, func(i *inputPiece) bool { return i.dropped })
	p.sent = p.taken
	for _, i := range p.input {
		p.sent += uint64(len(i.data))
	}
}

// consume removes the first n bytes of the waiting input. A piece that ends the input stays until
// the command was told.
func (p *process) consume(n uint64) {
	for len(p.input) > 0 {
		i := p.input[0]
		if uint64(len(i.data)) > n {
			i.data = i.data[n:]
			return
		}
		n -= uint64(len(i.data))
		i.data = nil
		if i.end {
			return
		}
		p.input = p.input[1:]
	}
}

func (c *Computer) status(p *process) *computerv1alpha1.ProcessStatus {
	return &computerv1alpha1.ProcessStatus{
		Process: p.ref.ID, EarliestOffset: c.earliest(p), NextOffset: p.next, InputOffset: p.sent,
		InputWindow: inputWindow, InputTaken: p.taken, End: p.end, Key: p.key,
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
	if l.capability != computerapi.CapabilityProcess {
		return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the lease is not on processes")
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

// digest is the same for two starts that ask for the same thing (CC-35).
func digest(r *computerv1alpha1.StartProcess) ([sha256.Size]byte, error) {
	r = proto.CloneOf(r)
	r.Lease, r.Epoch = "", 0
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	return sha256.Sum256(data), err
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
	case len(r.GetContainer()) > maxContainerBytes:
		return "no container has a name of more than 63 bytes"
	}
	return ""
}

// startProcess records the start and leaves the guest to another goroutine, so that no request waits
// for the guest behind it.
func (s *Session) startProcess(id uint64, r *computerv1alpha1.StartProcess) {
	if p := s.newProcess(id, r); p != nil {
		go s.c.start(s, id, p, proto.CloneOf(r))
	}
}

func (c *Computer) start(s *Session, id uint64, p *process, spec *computerv1alpha1.StartProcess) {
	// The computer's context, not the session's: a session that ends here leaves the command known.
	ctx, cancel := context.WithTimeout(c.ctx, startTimeout)
	defer cancel()
	c.nameContainer(ctx, p)
	// The command is saved before it can run, so that a halt after a restart knows of it.
	err := c.persist()
	switch {
	case err != nil:
		err = fmt.Errorf("%w: %w", ErrNotStarted, err)
	case !c.mayStart(p, cancel):
		// The halt may have been answered by now, and nothing sent before it is done after it (CC-26).
		err = fmt.Errorf("%w: it was stopped first", ErrNotStarted)
	default:
		err = c.processes.Start(ctx, p.ref, spec)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	notStarted := &computerv1alpha1.ProcessEnd{Code: 127, Reason: "the command did not start"}
	if refused := startRefusal(err); refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		// Another session may have attached to it meanwhile, and is told that it ended.
		delete(p.reached, s)
		delete(s.procs, p.ref.ID)
		c.finish(p, notStarted)
		c.drop(p)
		return
	}
	s.answerStatus(id, p)
	if errors.Is(err, ErrNotStarted) {
		c.finish(p, notStarted)
		return
	}
	// With any other error the command may run: it is kept, for a halt to reach, until the guest says
	// how it ended or that there is none.
	p.started = true
	// A halt, or the end of its lease, came while it started.
	if p.stopping {
		go c.terminate(p)
	}
	go c.follow(p)
}

// nameContainer has p name the container it is to run in where its start names none. Another Pod that
// goes on from a snapshot of this one may have another main container, or none yet when the guest is
// first asked for p. Nothing but c.start uses the container before p is started. Where the name is not
// to be had the start itself says why.
func (c *Computer) nameContainer(ctx context.Context, p *process) {
	if p.ref.Container != "" {
		return
	}
	name, err := c.processes.MainContainer(ctx)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p.ref.Container = name
}

// mayStart answers whether p was not stopped before it started. cancel is called if it is stopped
// while the start is under way.
func (c *Computer) mayStart(p *process, cancel func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	p.cancelStart = cancel
	return !p.stopping
}

// startRefusal is the refusal of a start that failed with err, or nil when it is not refused.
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
	sum, err := digest(r)
	if err != nil {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the request cannot be encoded")
		return nil
	}
	if p := s.c.find(s.principal.caller(), "", r.GetKey()); p != nil {
		if p.digest != sum {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, "")
			return nil
		}
		s.reach(l, p)
		s.whenKnown(id, []*process{p}, func() { s.answerStatus(id, p) })
		return nil
	}
	if s.stops(l, r.GetEpoch()) {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
		return nil
	}
	if s.c.power == asleep {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
		return nil
	}
	own, role := 0, 0
	for _, p := range s.c.procs {
		if p.end != nil {
			continue
		}
		if p.role != l.role {
			continue
		}
		role++
		if p.owner == s.principal.caller() {
			own++
		}
	}
	if own >= runningPerCaller || role >= runningPerRole {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many processes run")
		return nil
	}
	s.c.last++
	p := &process{
		ref:   ProcessRef{ID: "process-" + s.c.id + "-" + strconv.FormatUint(s.c.last, 10), Container: r.GetContainer()},
		owner: s.principal.caller(), key: r.GetKey(), endOfLife: r.GetEndOfLife(), takesInput: r.GetTakesInput(), digest: sum,
		role: l.role, lease: l, starter: s,
		reached: map[*Session]*lease{},
	}
	s.c.procs[p.ref.ID] = p
	s.c.changed()
	// Reached before it starts, so that a halt of the session meanwhile ends it.
	s.reach(l, p)
	return p
}

// find answers the caller's process that has the id or the key.
func (c *Computer) find(owner caller, id, key string) *process {
	for _, p := range c.procs {
		if p.owner == owner && (p.ref.ID == id || (key != "" && p.key == key)) {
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
		s.whenKnown(id, []*process{p}, func() { s.answerStatus(id, p) })
	}
}

func (s *Session) listProcesses(id uint64, r *computerv1alpha1.ListProcesses) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if _, refused := s.processLease(r.GetLease()); refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	var own []*process
	for _, p := range s.c.procs {
		if p.owner == s.principal.caller() {
			own = append(own, p)
		}
	}
	slices.SortFunc(own, func(a, b *process) int { return strings.Compare(a.ref.ID, b.ref.ID) })
	s.whenKnown(id, own, func() {
		list := &computerv1alpha1.ProcessList{}
		for _, p := range own {
			list.Processes = append(list.Processes, s.c.status(p))
		}
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Processes{Processes: list}})
	})
}

// whenKnown calls answer, which answers the request id, once the input that each of processes took is
// known. A guest that does not say in time has the request refused, since a client that is told less
// than was taken would send what the command does not get. It is called with the computer locked, as
// answer is.
func (s *Session) whenKnown(id uint64, processes []*process, answer func()) {
	if !slices.ContainsFunc(processes, func(p *process) bool { return p.inputUnknown }) {
		answer()
		return
	}
	go func() {
		late := time.After(signalTimeout)
		known := true
		for _, p := range processes {
			if p.learned == nil || !known {
				continue
			}
			select {
			case <-p.learned:
			case <-late:
				known = false
			}
		}
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		if !known {
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "the input taken is not known yet")
			return
		}
		answer()
	}()
}

// signalProcess asks the guest apart from the queue, and answers when it did.
func (s *Session) signalProcess(id uint64, r *computerv1alpha1.SignalProcess) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	l, refused := s.processLease(r.GetLease())
	p := s.procs[r.GetProcess()]
	switch {
	case s.ended:
		return
	case refused != nil:
	case p == nil || p.end != nil:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such process, or it ended")
	case r.GetSignal() < 1 || r.GetSignal() > 64:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "no such signal")
	case s.stops(l, s.epoch):
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	case s.c.power == asleep:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
	case s.signals >= waitingRequests:
		refused = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many signals wait")
	}
	if refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	s.signals++
	go func() {
		err := s.c.signal(s.c.processes, p, r.GetSignal())
		s.c.mu.Lock()
		defer s.c.mu.Unlock()
		s.signals--
		switch {
		case errors.Is(err, ErrAsleep):
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
			return
		case err != nil:
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "the signal was not delivered")
			return
		}
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_SignalSent{SignalSent: &computerv1alpha1.SignalSent{}}})
	}()
}

// stopProcess ends the process's group: SIGTERM now, and SIGKILL killGrace after it, also when the
// command ended before the others of its group did. It waits for neither. One that is still starting
// is ended once it started.
func (c *Computer) stopProcess(p *process) {
	// A command that ended without ever running has no group.
	if p.stopping || (p.end != nil && !p.started) {
		return
	}
	p.stopping, p.stopped, p.told = true, make(chan struct{}), make(chan struct{})
	c.changed()
	// Input that still waits is not given to a process that is being ended.
	p.dropInput(func(*inputPiece) bool { return true })
	switch {
	case p.started:
		go c.terminate(p)
	case p.cancelStart != nil:
		// A start that waits for an answer is not asked for again.
		p.cancelStart()
	}
}

// terminate sends SIGTERM to the group until it was delivered, and has it killed killGrace later. In a
// computer that sleeps it is the first thing asked of the guest at the wake (CC-27).
func (c *Computer) terminate(p *process) {
	defer close(p.told)
	c.mu.Lock()
	if c.departed {
		c.endDeparted(p)
	}
	c.mu.Unlock()
	for {
		if !c.whenRoused() {
			return
		}
		err := c.signal(c.guest, p, sigTerm)
		if c.sleeps() {
			// What the guest said is not taken: the one that wakes may go on from before.
			continue
		}
		if err == nil {
			break
		}
		if errors.Is(err, ErrNoProcess) || c.groupOver(p) {
			c.mu.Lock()
			defer c.mu.Unlock()
			p.groupGone()
			return
		}
		time.Sleep(retry)
	}
	time.AfterFunc(killGrace, func() { c.killGroup(p) })
}

// groupOver answers whether nothing more is asked of a stopped process's group: it is gone, the
// computer is closed, or the command ended so long ago that the guest need not know it.
func (c *Computer) groupOver(p *process) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return p.gone || c.ctx.Err() != nil || (p.end != nil && time.Since(p.ended) >= keptEnded)
}

func (c *Computer) signal(to Processes, p *process, signal int32) error {
	ctx, cancel := context.WithTimeout(c.ctx, signalTimeout)
	defer cancel()
	return to.Signal(ctx, p.ref, signal)
}

// killGroup sends SIGKILL to the group until the command ended and the signal was delivered, or the
// guest has none of it. It is sent before the time it is given up at is looked at, which may have
// passed while the computer slept.
func (c *Computer) killGroup(p *process) {
	c.mu.Lock()
	gone, ended := p.gone, p.end != nil
	c.mu.Unlock()
	if gone {
		return
	}
	err := c.signal(c.processes, p, sigKill)
	switch {
	case errors.Is(err, ErrNoProcess), ended && err == nil, !errors.Is(err, ErrAsleep) && c.groupOver(p):
		c.mu.Lock()
		defer c.mu.Unlock()
		p.groupGone()
	case c.ctx.Err() == nil:
		time.AfterFunc(retry, func() { c.killGroup(p) })
	}
}

// groupGone records that nothing is left to end of a stopped process.
func (p *process) groupGone() {
	if !p.gone {
		p.gone = true
		close(p.stopped)
	}
}

// askGone learns whether a stopped command that ended left no other process in its group, so that
// nothing waits for the time of its SIGKILL. It asks with SIGCONT, which ends nothing.
func (c *Computer) askGone(p *process) {
	if errors.Is(c.signal(c.processes, p, sigCont), ErrNoProcess) {
		c.mu.Lock()
		defer c.mu.Unlock()
		p.groupGone()
	}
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
		if errors.Is(err, ErrNoProcess) {
			end, err = &computerv1alpha1.ProcessEnd{Code: 127, Reason: "the computer has no such process"}, nil
		}
		if err == nil {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.finish(p, end)
			return
		}
		if c.again(c.ctx, err); c.ctx.Err() != nil {
			return
		}
	}
}

// finish records how the process ended and tells who reaches it.
func (c *Computer) finish(p *process, end *computerv1alpha1.ProcessEnd) {
	end.EndOffset = p.next
	p.end, p.ended, p.input = end, time.Now(), nil
	c.changed()
	switch {
	case !p.stopping || p.gone:
	case p.started:
		go c.askGone(p)
	default:
		p.groupGone()
	}
	for s, l := range p.reached {
		if s.leases[l.id] == l {
			s.event(l.id, true, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ProcessEnded{
				ProcessEnded: &computerv1alpha1.ProcessEnded{Process: p.ref.ID, End: end},
			}}, "")
		}
	}
	c.forget(p.owner)
	c.dropLater(p)
}

// dropLater forgets a process that ended once it was kept long enough. The clock may have been set
// back while the program did not run.
func (c *Computer) dropLater(p *process) {
	time.AfterFunc(min(keptEnded-time.Since(p.ended), keptEnded), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.drop(p)
	})
}

// forget drops the oldest ended processes of a caller past those that are kept.
func (c *Computer) forget(owner caller) {
	var ended []*process
	for _, p := range c.procs {
		if p.end != nil && p.owner == owner {
			ended = append(ended, p)
		}
	}
	slices.SortFunc(ended, func(a, b *process) int { return a.ended.Compare(b.ended) })
	for _, p := range ended[:max(0, len(ended)-endedPerCaller)] {
		c.drop(p)
	}
}

func (c *Computer) drop(p *process) {
	delete(c.procs, p.ref.ID)
	c.changed()
	for s := range p.reached {
		delete(s.procs, p.ref.ID)
	}
}

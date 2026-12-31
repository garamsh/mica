package session

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const stdout = computerv1alpha1.Output_OUTPUT_STDOUT

// commands is Processes whose commands the test moves along.
type commands struct {
	mu      sync.Mutex
	changed chan struct{}
	run     map[string]*command
	order   []*command
	kept    uint64
	// startErr is what the next starts answer; hold, when set, keeps a start from returning.
	startErr error
	hold     chan struct{}
	// unreachable, when set, keeps a start from the guest until it is closed.
	unreachable chan struct{}
	// late is answered by a start whose command began all the same.
	late error
	// stall, when set, keeps a read of output from its beginning until it is closed.
	stall chan struct{}
	// hang keeps every signal from being answered, and fails is how many signals are lost.
	hang  bool
	fails int
	// silent keeps the guest from saying how much input a command took.
	silent bool
}

type command struct {
	ref     ProcessRef
	output  []byte
	signals []int32
	// ignores keeps the command running through SIGTERM.
	ignores bool
	// members are processes of the group that are left when the command ended.
	members bool
	end     *computerv1alpha1.ProcessEnd
	input   []byte
	// takes is how much input the command takes; a write beyond it waits.
	takes  int
	closed bool
	// holds keeps a write from answering until all of it was taken.
	holds bool
	// broken fails every write of input, which takes nothing.
	broken bool
}

func newCommands() *commands {
	return &commands{changed: make(chan struct{}), run: map[string]*command{}, kept: 1 << 20}
}

func (f *commands) tell() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *commands) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
	f.tell()
}

func (f *commands) Start(ctx context.Context, ref ProcessRef, _ *computerv1alpha1.StartProcess) error {
	f.mu.Lock()
	hold, unreachable := f.hold, f.unreachable
	f.mu.Unlock()
	if unreachable != nil {
		select {
		case <-unreachable:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	c := &command{ref: ref, takes: 1 << 20}
	f.run[ref.ID] = c
	f.order = append(f.order, c)
	return f.late
}

func (f *commands) Signal(ctx context.Context, ref ProcessRef, signal int32) error {
	f.mu.Lock()
	hang := f.hang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.run[ref.ID]
	if c == nil {
		return ErrNoProcess
	}
	if f.fails > 0 {
		f.fails--
		return errors.New("the signal was lost")
	}
	if c.end != nil && !c.members {
		return ErrNoProcess
	}
	c.signals = append(c.signals, signal)
	c.members = c.members && signal != sigKill
	if c.end == nil && (signal == sigKill || (signal == sigTerm && !c.ignores)) {
		c.end = &computerv1alpha1.ProcessEnd{Code: 128 + signal, Signal: signal}
	}
	f.tell()
	return nil
}

func (f *commands) WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error) {
	for {
		f.mu.Lock()
		c, changed := f.run[ref.ID], f.changed
		if c.broken {
			f.mu.Unlock()
			return uint64(len(c.input)), errors.New("the guest does not answer")
		}
		if int(offset) > len(c.input) {
			f.mu.Unlock()
			return 0, errors.New("a gap")
		}
		// Once ctx ended the command is given nothing more, also where it takes more by now.
		if ctx.Err() != nil {
			f.mu.Unlock()
			return uint64(len(c.input)), ctx.Err()
		}
		if data = data[min(len(c.input)-int(offset), len(data)):]; c.holds && len(data) > c.takes-len(c.input) {
			c.input = append(c.input, data[:max(0, c.takes-len(c.input))]...)
		} else if len(c.input) < c.takes || len(data) == 0 {
			n := min(c.takes-len(c.input), len(data))
			c.input = append(c.input, data[:n]...)
			c.closed = c.closed || (end && n == len(data))
			taken := uint64(len(c.input))
			f.mu.Unlock()
			return taken, nil
		}
		offset = uint64(len(c.input))
		f.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}

func (f *commands) Output(ctx context.Context, ref ProcessRef, from uint64, fn func(uint64, computerv1alpha1.Output, []byte) error) (*computerv1alpha1.ProcessEnd, error) {
	if f.stall != nil && from == 0 {
		select {
		case <-f.stall:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for {
		f.mu.Lock()
		c, changed := f.run[ref.ID], f.changed
		if c == nil {
			f.mu.Unlock()
			return nil, ErrNoProcess
		}
		length, end := uint64(len(c.output)), c.end
		if earliest := length - min(length, f.kept); from < earliest {
			f.mu.Unlock()
			return nil, &NotKeptError{Earliest: earliest}
		}
		if from > length {
			f.mu.Unlock()
			return nil, errors.New("the output is not that long")
		}
		data := slices.Clone(c.output[from:])
		f.mu.Unlock()
		if len(data) > 0 {
			if err := fn(from, stdout, data); err != nil {
				return nil, err
			}
			from += uint64(len(data))
			continue
		}
		if end != nil {
			return &computerv1alpha1.ProcessEnd{Code: end.Code, Signal: end.Signal}, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (f *commands) Adopt(ProcessRef) {}

func (f *commands) InputTaken(_ context.Context, ref ProcessRef) (uint64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.run[ref.ID]
	if c == nil || c.broken || f.silent {
		return 0, false, errors.New("the guest does not answer")
	}
	return uint64(len(c.input)), c.closed, nil
}

func (f *commands) KeptBytes() uint64 { return f.kept }

func (f *commands) MainContainer(context.Context) (string, error) { return "main", nil }

func (f *commands) signals(n int) []int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.order[n].signals)
}

func (f *commands) print(n int, text string) {
	f.set(func() { f.order[n].output = append(f.order[n].output, text...) })
}

func start(lease, key string, edit ...func(*computerv1alpha1.StartProcess)) *computerv1alpha1.ControlRequest {
	s := &computerv1alpha1.StartProcess{
		Lease: lease, Key: key, Epoch: 1, Command: []string{"sh"}, EndOfLife: computerv1alpha1.EndOfLife_END_OF_LIFE_ITSELF, TakesInput: true,
	}
	for _, e := range edit {
		e(s)
	}
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_StartProcess{StartProcess: s}}
}

func withLease(s *computerv1alpha1.StartProcess) {
	s.EndOfLife = computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE
}

func attach(lease, key string) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_AttachProcess{
		AttachProcess: &computerv1alpha1.AttachProcess{Lease: lease, Process: &computerv1alpha1.AttachProcess_Key{Key: key}},
	}}
}

func signal(lease, process string, n int32) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SignalProcess{
		SignalProcess: &computerv1alpha1.SignalProcess{Lease: lease, Process: process, Signal: n},
	}}
}

func list(lease string) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ListProcesses{
		ListProcesses: &computerv1alpha1.ListProcesses{Lease: lease},
	}}
}

func ended(e *computerv1alpha1.ControlEvent) bool { return e.GetProcessEnded() != nil }

// runner is a session with a lease on processes.
type runner struct {
	*client
	l string
}

func runs(t *testing.T, c *Computer, who Principal) runner {
	t.Helper()
	cl := open(t, c, who)
	return runner{client: cl, l: cl.lease(time.Minute)}
}

func (r runner) start(key string, edit ...func(*computerv1alpha1.StartProcess)) *computerv1alpha1.ProcessStatus {
	r.t.Helper()
	p := r.must(start(r.l, key, edit...)).GetProcess()
	synctest.Wait()
	return p
}

func commandsOf(c *Computer) *commands { return c.guest.(*commands) }

func TestAProcessStartsOnceForAKey(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := runs(t, c, anAgent)
		first := s.start("k")
		again := runs(t, c, anAgent)
		assert.Equal(t, first.GetProcess(), again.start("k").GetProcess())
		again.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, start(again.l, "k", withLease))
		require.Len(t, commandsOf(c).order, 1)

		other := runs(t, c, Principal{Name: "tool"})
		other.refused(reasonGone, attach(other.l, "k"))
		assert.Empty(t, other.must(list(other.l)).GetProcesses().GetProcesses(), "a caller sees its own only")
		other.refused(reasonGone, signal(other.l, first.GetProcess(), sigKill))
		assert.NotEqual(t, first.GetProcess(), other.start("k").GetProcess())

		for _, bad := range []func(*computerv1alpha1.StartProcess){
			func(s *computerv1alpha1.StartProcess) { s.Key = "" },
			func(s *computerv1alpha1.StartProcess) { s.Command = nil },
			func(s *computerv1alpha1.StartProcess) { s.EndOfLife = 0 },
			func(s *computerv1alpha1.StartProcess) { s.WorkingDir = "relative" },
			func(s *computerv1alpha1.StartProcess) { s.Container = strings.Repeat("c", 64) },
		} {
			s.refused(reasonInvalid, start(s.l, "bad", bad))
		}
		s.refused(reasonGone, start("lease-none", "k2"))
	})
}

func TestAProcessEnds(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := runs(t, c, anAgent)
		p := s.start("k")
		commandsOf(c).print(0, "hello")
		s.must(signal(s.l, p.GetProcess(), sigTerm))
		e := s.next(ended)
		assert.Equal(t, int32(sigTerm), e.GetProcessEnded().GetEnd().GetSignal())
		assert.Equal(t, uint64(5), e.GetProcessEnded().GetEnd().GetEndOffset())
		assert.Equal(t, computerv1alpha1.Trust_TRUST_GUEST, e.GetHeader().GetTrust())
		s.refused(reasonGone, signal(s.l, p.GetProcess(), sigTerm))

		status := s.must(attach(s.l, "k")).GetProcess()
		assert.Equal(t, uint64(5), status.GetNextOffset())
		require.NotNil(t, status.GetEnd())
	})
}

func TestEndedProcessesAreKeptByCaller(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, agent := runs(t, c, aPerson), runs(t, c, anAgent)
		mine := person.start("mine")
		person.must(signal(person.l, mine.GetProcess(), sigKill))
		for n := range endedPerCaller + 1 {
			p := agent.start(strconv.Itoa(n))
			agent.must(signal(agent.l, p.GetProcess(), sigKill))
			synctest.Wait()
		}
		assert.Len(t, agent.must(list(agent.l)).GetProcesses().GetProcesses(), endedPerCaller)
		assert.Len(t, person.must(list(person.l)).GetProcesses().GetProcesses(), 1)
		time.Sleep(keptEnded)
		synctest.Wait()
		assert.Empty(t, c.procs)
	})
}

func TestAStartThatFails(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		for err, reason := range map[error]computerv1alpha1.RefusalReason{
			ErrAsleep: computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, ErrTooMany: reasonLimit,
			ErrUnsupported: reasonUnsupported,
		} {
			f.set(func() { f.startErr = err })
			s.refused(reason, start(s.l, "k"))
		}
		f.set(func() { f.startErr = ErrNotStarted })
		p := s.must(start(s.l, "k")).GetProcess()
		assert.Equal(t, p.GetProcess(), s.next(ended).GetProcessEnded().GetProcess())
		assert.NotEmpty(t, s.must(attach(s.l, "k")).GetProcess().GetEnd().GetReason())
	})
}

// Each caller has its own room, and agents take every process they can while a person still runs
// a terminal.
func TestAgentsCannotKeepAPersonFromRunning(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		fill := func(r runner) {
			for n := range runningPerCaller {
				r.start(strconv.Itoa(n))
			}
			r.refused(reasonLimit, start(r.l, "more"))
		}
		fill(runs(t, c, anAgent))
		fill(runs(t, c, Principal{Name: "tool", Actor: "second"}))
		third := runs(t, c, Principal{Name: "tool", Actor: "third"})
		third.refused(reasonLimit, start(third.l, "k"))
		runs(t, c, aPerson).start("terminal")
	})
}

// What a person's script runs as an agent takes no room from what the same person runs (CC-42).
func TestTheSameCallerIsCountedInEachRoleApart(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		script := runner{client: openAs(t, c, aPerson, roleAgent)}
		script.l = script.lease(time.Minute)
		for n := range runningPerCaller {
			script.start(strconv.Itoa(n))
		}
		script.refused(reasonLimit, start(script.l, "more"))
		runs(t, c, aPerson).start("terminal")
	})
}

func TestSessionHaltEndsItsProcesses(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, other := runs(t, c, anAgent), runs(t, c, Principal{Name: "other"})
		f := commandsOf(c)
		s.start("obeys")
		stubborn := s.start("stubborn").GetProcess()
		other.start("others")
		f.set(func() { f.order[1].ignores = true })

		halted := time.Now()
		s.must(halt(sessionScope, 0))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
		assert.Equal(t, []int32{sigTerm}, f.signals(1))
		assert.Empty(t, f.signals(2))
		s.refused(reasonHalted, signal(s.l, stubborn, sigKill))
		s.next(ended)
		e := s.next(ended)
		assert.Equal(t, int32(sigKill), e.GetProcessEnded().GetEnd().GetSignal())
		assert.Equal(t, killGrace, time.Since(halted))

		s.refused(reasonHalted, start(s.l, "new", func(p *computerv1alpha1.StartProcess) { p.Epoch = 2 }))
		s.must(resume(sessionScope, 0))
		s.refused(reasonHalted, start(s.l, "new"))
		s.must(start(s.l, "new", func(p *computerv1alpha1.StartProcess) { p.Epoch = 2 }))
	})
}

func TestComputerHaltEndsWhatAgentsStarted(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent, person := runs(t, c, anAgent), runs(t, c, aPerson)
		agent.start("left behind")
		person.start("persons")
		agent.s.Close()
		f := commandsOf(c)
		assert.Empty(t, f.signals(0), "a process that ends by itself goes on without its session")

		person.must(halt(computerScope, rolePerson))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
		assert.Empty(t, f.signals(1))

		again := runs(t, c, anAgent)
		again.refused(reasonHalted, start(again.l, "new"))
		person.start("still a person's")
	})
}

// A halt that comes while a command is still starting ends it as soon as it has started.
func TestHaltWhileStarting(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		hold := make(chan struct{})
		f.set(func() { f.hold = hold })
		id := s.send(start(s.l, "k"))
		synctest.Wait()
		s.must(halt(sessionScope, 0))
		close(hold)
		require.NotNil(t, s.answer(id).GetProcess())
		s.next(ended)
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
	})
}

// A start the guest has not answered is given up by the halt, so that the guest cannot run it later.
func TestAHaltGivesUpAStartThatIsNotAnswered(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		unreachable := make(chan struct{})
		f.set(func() { f.unreachable = unreachable })
		id := s.send(start(s.l, "k"))
		synctest.Wait()
		s.must(halt(sessionScope, 0))
		synctest.Wait()
		close(unreachable)
		require.NotNil(t, s.answer(id).GetProcess())
		s.next(ended)
		assert.Empty(t, f.order)
	})
}

func TestEndOfLifeWithTheLease(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		s.start("with the lease", withLease)
		s.start("by itself")
		s.must(release(s.l))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
		assert.Empty(t, f.signals(1))
	})
}

type media struct {
	t *testing.T
	m *Media
}

func (r runner) media() media {
	r.t.Helper()
	m, err := r.s.OpenMedia()
	require.NoError(r.t, err)
	got := media{t: r.t, m: m}
	require.NotNil(r.t, got.receive().GetMediaOpened())
	return got
}

func (m media) receive() *computerv1alpha1.MediaMessage {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(m.t.Context(), 5*time.Second)
	defer cancel()
	msg, _, err := m.m.Receive(ctx)
	require.NoError(m.t, err)
	return msg
}

func (m media) output() *computerv1alpha1.ProcessOutput {
	m.t.Helper()
	msg := m.receive()
	require.NotNil(m.t, msg.GetEvent().GetProcessOutput(), "%v", msg)
	return msg.GetEvent().GetProcessOutput()
}

func (m media) read(lease, process string, offset uint64) {
	m.m.Handle(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_ReadProcess{
		ReadProcess: &computerv1alpha1.ReadProcess{Lease: lease, Process: process, Offset: offset},
	}})
}

func (m media) write(lease, process string, offset uint64, data string, end bool) {
	m.m.Handle(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ProcessInput{
		ProcessInput: &computerv1alpha1.ProcessInput{Lease: lease, Process: process, Epoch: 1, Offset: offset, Data: []byte(data), End: end},
	}})
}

func (m media) refusal() *computerv1alpha1.Refusal {
	m.t.Helper()
	msg := m.receive()
	require.NotNil(m.t, msg.GetMediaRefused(), "%v", msg)
	return msg.GetMediaRefused().GetRefusal()
}

func (m media) taken() uint64 {
	m.t.Helper()
	msg := m.receive()
	require.NotNil(m.t, msg.GetProcessInputTaken(), "%v", msg)
	return msg.GetProcessInputTaken().GetOffset()
}

func TestOutput(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k").GetProcess()
		m := s.media()
		m.read(s.l, p, 0)
		f.print(0, "one")
		assert.Equal(t, "one", string(m.output().GetData()))
		m.read(s.l, p, 1)
		assert.Equal(t, "ne", string(m.output().GetData()), "a later read takes the earlier one's place")
		f.print(0, "two")
		assert.Equal(t, uint64(3), m.output().GetOffset())

		m.read(s.l, p, 7)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason())
		m.read(s.l, "no such", 0)
		assert.Equal(t, reasonGone, m.refusal().GetReason())

		f.set(func() { f.kept = 4 })
		m.read(s.l, p, 0)
		got := m.refusal()
		assert.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, got.GetReason())
		assert.Equal(t, uint64(2), got.GetEarliestOffset())
	})
}

// A client that does not read does not stop the command, and sees what it missed as a gap.
func TestASlowReader(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		f.set(func() { f.kept = 2 })
		p := s.start("k").GetProcess()
		m := s.media()
		m.read(s.l, p, 0)
		for range mediaQueue + 8 {
			f.print(0, "ab")
			synctest.Wait()
		}
		s.must(renew(""))
		assert.Equal(t, uint64(2*(mediaQueue+8)), s.must(attach(s.l, "k")).GetProcess().GetNextOffset())
		next, gap := uint64(0), false
		for next < 2*(mediaQueue+8) {
			o := m.output()
			gap = gap || o.GetOffset() > next
			next = o.GetOffset() + uint64(len(o.GetData()))
		}
		assert.True(t, gap)
	})
}

func TestAReadEndsWithItsLease(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k").GetProcess()
		m := s.media()
		m.read(s.l, p, 0)
		s.must(release(s.l))
		f.print(0, "after")
		synctest.Wait()
		assert.Empty(t, m.m.out)
	})
}

func TestInput(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k").GetProcess()
		m := s.media()
		m.write(s.l, p, 0, "abc", false)
		assert.Equal(t, uint64(3), m.taken())
		m.write(s.l, p, 1, "bcde", false)
		assert.Equal(t, uint64(5), m.taken())
		assert.Equal(t, "abcde", string(f.order[0].input), "what was sent is not written twice")
		m.write(s.l, p, 9, "x", false)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason())

		// The command stops taking input: the window fills and no more is taken in.
		f.set(func() { f.order[0].takes = 5 })
		m.write(s.l, p, 5, string(make([]byte, inputWindow)), false)
		synctest.Wait()
		m.write(s.l, p, 5+inputWindow, "x", false)
		assert.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, m.refusal().GetReason())
		f.set(func() { f.order[0].takes = 1 << 20 })
		assert.Equal(t, uint64(5+inputWindow), m.taken())

		m.write(s.l, p, 5+inputWindow, "", true)
		m.taken()
		synctest.Wait()
		assert.True(t, f.order[0].closed)
		m.write(s.l, p, 5+inputWindow, "x", false)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason())

		s.must(halt(sessionScope, 0))
		m.write(s.l, p, 5+inputWindow, "", false)
		assert.Contains(t, []computerv1alpha1.RefusalReason{reasonHalted, reasonGone}, m.refusal().GetReason())
	})
}

func TestMedia(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := runs(t, c, anAgent)
		first := s.media()
		s.media()
		_, _, err := first.m.Receive(t.Context())
		require.ErrorIs(t, err, ErrEnded, "a second connection replaces the first")
		s.s.Close()
		_, err = s.s.OpenMedia()
		require.ErrorIs(t, err, ErrEnded)
	})
}

// A command that may have started is reached by a halt, and is not started again.
func TestAStartWithAnUnknownOutcome(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		f.set(func() { f.late = errors.New("the connection to the guest broke") })
		p := s.start("k")
		assert.Nil(t, p.GetEnd())
		assert.Equal(t, p.GetProcess(), s.start("k").GetProcess())
		require.Len(t, f.order, 1)
		runs(t, c, aPerson).must(halt(computerScope, rolePerson))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
	})
}

// A start the guest never answers is bounded, and ends once the guest says it has no such command.
func TestAStartThatNeverBegan(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		f.set(func() { f.startErr = context.DeadlineExceeded })
		p := s.must(start(s.l, "k")).GetProcess()
		assert.Equal(t, p.GetProcess(), s.next(ended).GetProcessEnded().GetProcess())
		assert.NotEmpty(t, s.must(attach(s.l, "k")).GetProcess().GetEnd().GetReason())
	})
}

// A guest that answers no signal and no start holds up no renewal and no release.
func TestAGuestThatDoesNotAnswer(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, aPerson), commandsOf(c)
		p := s.start("k").GetProcess()
		hold := make(chan struct{})
		f.set(func() { f.hang, f.hold = true, hold })
		var waiting []uint64
		for range waitingRequests {
			waiting = append(waiting, s.send(signal(s.l, p, 1)))
		}
		s.refused(reasonLimit, signal(s.l, p, 1))
		starting := s.send(start(s.l, "other"))
		sent := time.Now()
		s.must(renew(""))
		s.must(release(s.l))
		assert.Zero(t, time.Since(sent))
		assert.Equal(t, reasonGone, s.answer(waiting[0]).GetRefusal().GetReason())
		assert.Equal(t, signalTimeout, time.Since(sent))
		close(hold)
		require.NotNil(t, s.answer(starting).GetProcess())
	})
}

// A person's process goes on through a computer halt, also one an agent's session attached to,
// which only loses what it may do with it.
func TestAComputerHaltLeavesAPersonsProcess(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person := runs(t, c, aPerson)
		p := person.start("terminal").GetProcess()
		script := runner{client: openAs(t, c, aPerson, roleAgent)}
		script.l = script.lease(time.Minute)
		script.must(attach(script.l, "terminal"))
		f, m := commandsOf(c), script.media()
		f.set(func() { f.order[0].takes = 1 })
		m.write(script.l, p, 0, "ab", false)
		assert.Equal(t, uint64(1), m.taken())

		runs(t, c, anAgent).must(halt(computerScope, roleAgent))
		f.set(func() { f.order[0].takes = 1 << 20 })
		synctest.Wait()
		assert.Empty(t, f.signals(0))
		assert.Equal(t, "a", string(f.order[0].input), "what waited is dropped")
		script.refused(reasonHalted, signal(script.l, p, sigTerm))
		m.write(script.l, p, 1, "c", false)
		assert.Equal(t, reasonHalted, m.refusal().GetReason())
		person.must(signal(person.l, p, 1))
	})
}

// A halt of a session that only attached drops its own input and leaves the person's (CC-26).
func TestASessionHaltLeavesThePersonsInput(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, script, id := sharedTerminal(t, c)
		f := commandsOf(c)
		pm, sm := person.media(), script.media()
		f.set(func() { f.order[0].takes = 0 })
		pm.write(person.l, id, 0, "per", false)
		sm.write(script.l, id, 3, "agent", true)
		synctest.Wait()
		script.must(halt(sessionScope, 0))
		f.set(func() { f.order[0].takes = 1 << 20 })
		synctest.Wait()
		assert.Equal(t, "per", string(f.order[0].input))
		assert.False(t, f.order[0].closed)
	})
}

// A halt of a session that only attached to another's process stops what that session does with it,
// and leaves the process (CC-26).
func TestASessionHaltLeavesAnotherSessionsProcess(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		starter := runs(t, c, anAgent)
		p := starter.start("shared").GetProcess()
		other := runs(t, c, anAgent)
		other.must(attach(other.l, "shared"))
		f, m := commandsOf(c), other.media()
		f.set(func() { f.order[0].takes = 1 })
		m.write(other.l, p, 0, "ab", false)
		assert.Equal(t, uint64(1), m.taken())

		other.must(halt(sessionScope, 0))
		f.set(func() { f.order[0].takes = 1 << 20 })
		synctest.Wait()
		assert.Empty(t, f.signals(0))
		assert.Equal(t, "a", string(f.order[0].input), "what waited is dropped")
		other.refused(reasonHalted, signal(other.l, p, sigTerm))
		starter.must(signal(starter.l, p, 1))
	})
}

// A process whose session is over is ended by the halt of a session that took it over, which is
// one that holds a lease on processes (CC-26).
func TestASessionHaltEndsAProcessItTookOver(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		starter := runs(t, c, anAgent)
		starter.start("left")
		starter.s.Close()

		gaveUp, heir := runs(t, c, anAgent), runs(t, c, anAgent)
		gaveUp.must(attach(gaveUp.l, "left"))
		gaveUp.must(release(gaveUp.l))
		heir.must(attach(heir.l, "left"))
		f := commandsOf(c)

		gaveUp.must(halt(sessionScope, 0))
		synctest.Wait()
		assert.Empty(t, f.signals(0))

		heir.must(halt(sessionScope, 0))
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
	})
}

// sharedTerminal is a person's process with a session of the same caller in the role agent attached.
func sharedTerminal(t *testing.T, c *Computer) (person, script runner, id string) {
	t.Helper()
	person = runs(t, c, aPerson)
	id = person.start("terminal").GetProcess()
	script = runner{client: openAs(t, c, aPerson, roleAgent)}
	script.l = script.lease(time.Minute)
	script.must(attach(script.l, "terminal"))
	return person, script, id
}

func TestAComputerHaltDropsTheAgentsInputAlone(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, script, id := sharedTerminal(t, c)
		f := commandsOf(c)
		pm, sm := person.media(), script.media()
		sm.write(script.l, id, 0, "a", false)
		synctest.Wait()
		f.set(func() { f.order[0].takes = 1 })
		pm.write(person.l, id, 1, "per", false)
		sm.write(script.l, id, 4, "agent", true)
		pm.write(person.l, id, 1, "per", false)
		synctest.Wait()

		runs(t, c, anAgent).must(halt(computerScope, roleAgent))
		f.set(func() { f.order[0].takes = 1 << 20 })
		synctest.Wait()
		assert.Equal(t, "aper", string(f.order[0].input))
		assert.False(t, f.order[0].closed, "the dropped end of the input is not done")
		pm.write(person.l, id, 4, "son", true)
		synctest.Wait()
		assert.Equal(t, "aperson", string(f.order[0].input))
		assert.True(t, f.order[0].closed)
	})
}

// What the command took of a write that a halt stopped is counted.
func TestAStoppedWriteCountsWhatWasTaken(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, script, id := sharedTerminal(t, c)
		f := commandsOf(c)
		f.set(func() { f.order[0].takes, f.order[0].holds = 2, true })
		script.media().write(script.l, id, 0, "abcd", false)
		synctest.Wait()

		runs(t, c, anAgent).must(halt(computerScope, roleAgent))
		synctest.Wait()
		status := person.must(attach(person.l, "terminal")).GetProcess()
		assert.Equal(t, uint64(2), status.GetInputTaken())
		assert.Equal(t, uint64(2), status.GetInputOffset())
	})
}

// Between a failed write and the next, input a halt drops is counted no longer.
func TestInputDroppedAfterAFailedWriteIsNotCounted(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, script, id := sharedTerminal(t, c)
		f := commandsOf(c)
		pm, sm := person.media(), script.media()
		f.set(func() { f.order[0].broken = true })
		pm.write(person.l, id, 0, "per", false)
		sm.write(script.l, id, 3, "agent", false)
		synctest.Wait()

		script.must(halt(sessionScope, 0))

		status := person.must(attach(person.l, "terminal")).GetProcess()
		assert.Equal(t, uint64(3), status.GetInputOffset())
		f.set(func() { f.order[0].broken = false })
		time.Sleep(retry)
		synctest.Wait()
		assert.Equal(t, "per", string(f.order[0].input))
	})
}

// A command that is being ended takes no more of what waits.
func TestAProcessBeingEndedTakesNoMoreInput(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k", withLease).GetProcess()
		f.set(func() { f.order[0].takes, f.order[0].ignores = 1, true })
		s.media().write(s.l, p, 0, "ab", false)
		synctest.Wait()

		s.must(release(s.l))
		f.set(func() { f.order[0].takes = 1 << 20 })
		synctest.Wait()
		assert.Equal(t, "a", string(f.order[0].input))
	})
}

func TestInputSentBeforeAHaltIsRefusedAfterTheResume(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		// Attached, so that the halt leaves the process to be written to.
		starter, person := runs(t, c, aPerson), runs(t, c, aPerson)
		p := starter.start("terminal").GetProcess()
		person.must(attach(person.l, "terminal"))
		m := person.media()
		person.must(halt(sessionScope, 0))
		person.must(resume(sessionScope, 0))
		// write names epoch 1, which the halt left behind.
		m.write(person.l, p, 0, "a", false)
		assert.Equal(t, reasonHalted, m.refusal().GetReason())
	})
}

func TestCloseDoesNotWaitForWhatEndedAtOnce(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		runs(t, c, anAgent).start("obeys", withLease)
		at := time.Now()
		c.Close()
		assert.Zero(t, time.Since(at))
	})
}

// The rest of a group is ended also when its command ended first.
func TestAHaltEndsAGroupWhoseCommandEnded(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		s.start("leads and leaves")
		s.start("ended long before")
		f.set(func() { f.order[0].members, f.order[1].members = true, true })
		f.set(func() { f.order[1].end = &computerv1alpha1.ProcessEnd{} })
		s.next(ended)

		s.must(halt(sessionScope, 0))
		time.Sleep(killGrace)
		synctest.Wait()
		// The command that ended under the halt has its group asked after, which ends nothing.
		assert.Equal(t, []int32{sigTerm, sigCont, sigKill}, f.signals(0))
		assert.Equal(t, []int32{sigTerm, sigKill}, f.signals(1))
	})
}

// A guest may not be reached, as while the computer sleeps.
func TestASignalThatIsLostIsSentAgain(t *testing.T) {
	for _, lost := range []int32{sigTerm, sigKill} {
		run(t, func(t *testing.T, c *Computer, _ *policy) {
			s, f := runs(t, c, anAgent), commandsOf(c)
			s.start("k")
			if lost == sigTerm {
				f.set(func() { f.fails = 10 })
			} else {
				f.set(func() { f.order[0].ignores = true })
			}
			s.must(halt(sessionScope, 0))
			synctest.Wait()
			if lost == sigKill {
				f.set(func() { f.fails = 3 })
			}
			e := s.next(ended)
			assert.Equal(t, lost, e.GetProcessEnded().GetEnd().GetSignal())
		})
	}
}

func TestCloseEndsWhatItsLeasesHeld(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		s.start("obeys", withLease)
		s.start("stubborn", withLease)
		s.start("by itself")
		f.set(func() { f.order[1].ignores = true })
		c.Close()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
		assert.Equal(t, []int32{sigTerm, sigKill}, f.signals(1))
		assert.Empty(t, f.signals(2))
	})
}

func TestTheEndOfASessionEndsWhatItsLeasesHeld(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		s.start("k", withLease)
		s.s.Close()
		synctest.Wait()
		assert.Equal(t, []int32{sigTerm}, f.signals(0))
	})
}

// A start goes on when its session ends before the guest answered.
func TestAStartOutlivesItsSession(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		hold := make(chan struct{})
		f.set(func() { f.hold = hold })
		s.send(start(s.l, "k"))
		synctest.Wait()
		s.s.Close()
		close(hold)
		synctest.Wait()
		again := runs(t, c, anAgent)
		assert.Nil(t, again.must(attach(again.l, "k")).GetProcess().GetEnd())
	})
}

// A process is the caller's own also on the media connection, and needs its lease and a credential.
func TestWhoMayReadAndWrite(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := runs(t, c, anAgent)
		p := s.start("k").GetProcess()
		other := runs(t, c, Principal{Name: "other"})
		m := other.media()
		m.read(other.l, p, 0)
		assert.Equal(t, reasonGone, m.refusal().GetReason())
		m.write(other.l, p, 0, "x", false)
		assert.Equal(t, reasonGone, m.refusal().GetReason())

		s.refused(reasonGone, signal("lease-none", p, 1))
		s.refused(reasonGone, list("lease-none"))

		expiring := runs(t, c, Principal{Name: "tool", Expires: time.Now().Add(time.Second)})
		own := expiring.start("own").GetProcess()
		em := expiring.media()
		time.Sleep(time.Second)
		em.read(expiring.l, own, 0)
		assert.Equal(t, reasonExpired, em.refusal().GetReason())
		em.write(expiring.l, own, 0, "x", false)
		assert.Equal(t, reasonExpired, em.refusal().GetReason())
		assert.Empty(t, commandsOf(c).order[1].input)
	})
}

func TestOutputIsMarkedAndEndsWithItsLease(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k").GetProcess()
		m := s.media()
		m.read(s.l, p, 0)
		for n := range 2 {
			f.print(0, "ab")
			e := m.receive().GetEvent()
			h := e.GetHeader()
			assert.Equal(t, s.l, h.GetStream())
			assert.Equal(t, uint64(n+1), h.GetSequence())
			assert.Equal(t, "process/v1alpha1", h.GetSource())
			assert.Equal(t, computerv1alpha1.Trust_TRUST_GUEST, h.GetTrust())
		}
		for range mediaQueue + 1 {
			f.print(0, "ab")
			synctest.Wait()
		}
		s.must(release(s.l))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, err := m.m.Receive(ctx)
		assert.ErrorIs(t, err, context.DeadlineExceeded, "what waited is not given after the lease")
	})
}

// A session that reads nothing of what was taken holds up no other session's input.
func TestInputOfAClientThatDoesNotRead(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s, f := runs(t, c, anAgent), commandsOf(c)
		p := s.start("k").GetProcess()
		m := s.media()
		for n := range mediaQueue + 8 {
			m.write(s.l, p, uint64(n), "x", false)
			synctest.Wait()
		}
		assert.Len(t, f.order[0].input, mediaQueue+8)
		assert.Equal(t, uint64(mediaQueue+8), m.taken())
	})
}

// The guest says why a command was cut short, and it is kept and saved.
func TestTheReasonOfAGuestIsKeptShort(t *testing.T) {
	end, err := endOf(&v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT, Reason: "a" + strings.Repeat("é", reasonBytes)})
	require.NoError(t, err)
	assert.Equal(t, "a"+strings.Repeat("é", (reasonBytes-1)/2), end.GetReason(), "no character is cut in two")
}

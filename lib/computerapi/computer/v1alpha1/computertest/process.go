package computertest

import (
	"crypto/rand"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/internal/script"
)

const (
	withLease = computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE
	itself    = computerv1alpha1.EndOfLife_END_OF_LIFE_ITSELF

	reasonGone    = computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE
	reasonInvalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
)

func processScenarios() []Scenario {
	return []Scenario{
		{Name: "ProcessStart", Part: PartSession, Covers: []string{"CC-35"}, Needs: needsProcess, run: checkStart},
		{Name: "ProcessOfAnotherCaller", Part: PartSession, Covers: []string{"CC-35"}, Needs: needsProcess, run: checkOthersProcess},
		{Name: "ProcessEndOfLife", Part: PartSession, Covers: []string{"CC-36"}, Needs: needsProcess, run: checkEndOfLife},
		{Name: "ProcessOutput", Part: PartSession, Covers: []string{"CC-37"}, Needs: needsProcess, run: checkOutput},
		{Name: "ProcessInput", Part: PartSession, Covers: []string{"CC-38"}, Needs: needsProcess, run: checkInput},
		{Name: "ProcessInputWindow", Part: PartSession, Covers: []string{"CC-38"}, Needs: needsProcess, run: checkInputWindow},
		{Name: "ProcessSignal", Part: PartSession, Covers: []string{"CC-39"}, Needs: needsProcess, run: checkSignal},
		{Name: "ProcessesNeedALease", Part: PartSession, Covers: []string{"CC-35"}, Needs: needsProcess, run: checkNoLease},
	}
}

func (c *session) starting(lease string, command []string, life computerv1alpha1.EndOfLife) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_StartProcess{StartProcess: &computerv1alpha1.StartProcess{
		Lease: lease, Key: rand.Text(), Epoch: c.epochNow(), Command: command, EndOfLife: life, TakesInput: command[0] != "sh",
	}}}
}

func (c *session) start(lease string, command []string, life computerv1alpha1.EndOfLife) *computerv1alpha1.ProcessStatus {
	c.Helper()
	got := c.must(c.starting(lease, command, life)).GetProcess()
	require.NotEmpty(c, got.GetProcess())
	return got
}

// exit waits for the end of a process.
func (c *session) exit(process string) *computerv1alpha1.ProcessEnd {
	c.Helper()
	return c.event("the end of a process", 0, func(e *computerv1alpha1.ControlEvent) bool {
		return e.GetProcessEnded().GetProcess() == process
	}).GetProcessEnded().GetEnd()
}

// exitSeenBy waits for the end of a process whose own lease may be over, by asking under another.
func (c *session) exitSeenBy(lease, process string) *computerv1alpha1.ProcessEnd {
	c.Helper()
	var end *computerv1alpha1.ProcessEnd
	c.eventually("the process to end", func() bool {
		end = c.must(attaching(lease, process, "")).GetProcess().GetEnd()
		return end != nil
	})
	return end
}

func attaching(lease, id, key string) *computerv1alpha1.ControlRequest {
	a := &computerv1alpha1.AttachProcess{Lease: lease, Process: &computerv1alpha1.AttachProcess_Id{Id: id}}
	if id == "" {
		a.Process = &computerv1alpha1.AttachProcess_Key{Key: key}
	}
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_AttachProcess{AttachProcess: a}}
}

func signalling(lease, process string, signal int32) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SignalProcess{SignalProcess: &computerv1alpha1.SignalProcess{Lease: lease, Process: process, Signal: signal}}}
}

// processes are what ListProcesses answers, by their id.
func (c *session) processes(lease string) map[string]*computerv1alpha1.ProcessStatus {
	c.Helper()
	got := map[string]*computerv1alpha1.ProcessStatus{}
	for _, p := range c.must(listing(lease)).GetProcesses().GetProcesses() {
		got[p.GetProcess()] = p
	}
	return got
}

func listing(lease string) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ListProcesses{ListProcesses: &computerv1alpha1.ListProcesses{Lease: lease}}}
}

// read asks for a process's output from offset on.
func (c *session) read(id uint64, lease, process string, offset uint64) {
	c.Helper()
	require.NoError(c, c.media.conn.Send(&computerv1alpha1.MediaRequest{Id: id, Request: &computerv1alpha1.MediaRequest_ReadProcess{ReadProcess: &computerv1alpha1.ReadProcess{Lease: lease, Process: process, Offset: offset}}}))
}

// output joins what a read of a process from offset gave, among the messages at or after from,
// checking that its pieces follow each other. What an earlier read still gave comes before it.
func (c *session) output(process string, from int, offset uint64) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	var data []byte
	begun := false
	for _, m := range c.media.messages[from:] {
		p := m.GetEvent().GetProcessOutput()
		if p.GetProcess() != process {
			continue
		}
		if p.GetOffset() == offset {
			begun, data = true, nil
		}
		if begun {
			require.Equal(c, offset+uint64(len(data)), p.GetOffset(), "a piece follows the one before it")
			data = append(data, p.GetData()...)
		}
	}
	return data
}

// printed reads a process's output from offset until it is want.
func (c *session) printed(lease, process string, offset uint64, want string) {
	c.Helper()
	from := c.mediaMark()
	c.read(20, lease, process, offset)
	c.eventually("the output "+want, func() bool {
		data := c.output(process, from, offset)
		require.LessOrEqual(c, len(data), len(want), "the process printed %q", data)
		return string(data) == want
	})
}

func (c *session) input(id uint64, lease, process string, offset uint64, data []byte, end bool) {
	c.Helper()
	c.inputOf(c.epochNow(), id, lease, process, offset, data, end)
}

// inputOf sends input that names an epoch.
func (c *session) inputOf(epoch, id uint64, lease, process string, offset uint64, data []byte, end bool) {
	c.Helper()
	require.NoError(c, c.media.conn.Send(&computerv1alpha1.MediaRequest{Id: id, Request: &computerv1alpha1.MediaRequest_ProcessInput{ProcessInput: &computerv1alpha1.ProcessInput{
		Lease: lease, Process: process, Epoch: epoch, Offset: offset, Data: data, End: end,
	}}}))
}

// The lease is the longest there is, as a case starts and ends many processes under it.
func (s *suite) runs(cred Credential, role computerv1alpha1.Role) (*session, string) {
	s.Helper()
	c := s.open(cred)
	c.openMedia()
	return c, c.acquire(computerapi.CapabilityProcess, role, 0, ttl(time.Minute)).GetLease()
}

func checkStart(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	r := c.starting(lease, script.Echo("once"), itself)
	first := c.must(proto.CloneOf(r)).GetProcess()
	end := c.exit(first.GetProcess())
	assert.Zero(s, end.GetCode())
	assert.Equal(s, uint64(len("once\n")), end.GetEndOffset())
	c.printed(lease, first.GetProcess(), 0, "once\n")

	again := c.must(proto.CloneOf(r)).GetProcess()
	assert.Equal(s, first.GetProcess(), again.GetProcess(), "a start under one key is done once")
	assert.NotNil(s, again.GetEnd())
	later, lease2 := s.runs(s.Agent, agent)
	r.GetStartProcess().Lease, r.GetStartProcess().Epoch = lease2, later.epochNow()
	assert.Equal(s, first.GetProcess(), later.must(proto.CloneOf(r)).GetProcess().GetProcess(), "in a later session too")
	r.GetStartProcess().Command = script.Echo("other")
	later.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, r)

	failed := c.exit(c.start(lease, script.Shell(script.Fail), withLease).GetProcess())
	assert.Equal(s, int32(3), failed.GetCode())
	for _, broken := range []func(*computerv1alpha1.StartProcess){
		func(p *computerv1alpha1.StartProcess) { p.Key = "" },
		func(p *computerv1alpha1.StartProcess) { p.Command = nil },
		func(p *computerv1alpha1.StartProcess) { p.EndOfLife = 0 },
		func(p *computerv1alpha1.StartProcess) { p.WorkingDir = "relative" },
	} {
		r := c.starting(lease, script.Echo("no"), itself)
		broken(r.GetStartProcess())
		c.refused(reasonInvalid, r)
	}
}

func checkOthersProcess(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	r := c.starting(lease, script.Wait(), withLease)
	id := c.must(r).GetProcess().GetProcess()
	for _, cred := range []Credential{s.OtherAgent, s.Person} {
		role := agent
		if cred.Token == s.Person.Token {
			role = person
		}
		other, mine := s.runs(cred, role)
		other.refused(reasonGone, attaching(mine, id, ""))
		other.refused(reasonGone, attaching(mine, "", r.GetStartProcess().GetKey()))
		other.refused(reasonGone, signalling(mine, id, 15))
		assert.Empty(s, other.processes(mine))
		other.read(32, mine, id, 0)
		assert.Equal(s, reasonGone.String(), other.refusal(32).GetReason().String(), "its output is not read")
		other.input(33, mine, id, 0, []byte("no"), false)
		assert.Equal(s, reasonGone.String(), other.refusal(33).GetReason().String(), "it takes no input")
	}
}

func checkEndOfLife(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	ends := c.starting(lease, script.Wait(), withLease)
	goes := c.starting(lease, script.Copy(), itself)
	first, second := c.must(ends).GetProcess().GetProcess(), c.must(goes).GetProcess().GetProcess()
	c.input(30, lease, second, 0, []byte("kept\n"), false)
	c.printed(lease, second, 0, "kept\n")
	require.NoError(s, c.conn.Close())

	later, lease2 := s.runs(s.Agent, agent)
	s.eventually("the process to end with its lease", func() bool {
		return later.must(attaching(lease2, first, "")).GetProcess().GetEnd() != nil
	})
	found := later.must(attaching(lease2, "", goes.GetStartProcess().GetKey())).GetProcess()
	assert.Equal(s, second, found.GetProcess())
	assert.Nil(s, found.GetEnd())
	assert.Equal(s, uint64(5), found.GetInputOffset())
	assert.Equal(s, uint64(5), found.GetNextOffset())
	listed := later.processes(lease2)
	assert.Equal(s, goes.GetStartProcess().GetKey(), listed[second].GetKey(), "a client that lost its keys finds them")
	assert.Nil(s, listed[second].GetEnd())
	assert.NotNil(s, listed[first].GetEnd())
	later.printed(lease2, second, 0, "kept\n")
	later.input(31, lease2, second, found.GetInputOffset(), []byte("on\n"), true)
	assert.Zero(s, later.exit(second).GetCode())
	later.printed(lease2, second, 5, "on\n")

	// A lease that ends while its session goes on ends the process too.
	short := later.acquire(computerapi.CapabilityProcess, agent, 0, ttl(time.Second)).GetLease()
	third := later.start(short, script.Wait(), withLease).GetProcess()
	assert.Equal(s, int32(15), later.exitSeenBy(lease2, third).GetSignal())
}

func checkOutput(s *suite) {
	kept := s.capability(computerapi.CapabilityProcess).GetProcess().GetKeptOutputBytes()
	c, lease := s.runs(s.Agent, agent)
	total := 2 * kept / script.LineBytes * script.LineBytes
	id := c.start(lease, script.Lines(int(total/script.LineBytes)), itself).GetProcess()
	assert.Equal(s, total, c.exit(id).GetEndOffset(), "a process nobody reads runs to its end")

	c.read(40, lease, id, 0)
	refused := c.refusal(40)
	require.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED.String(), refused.GetReason().String())
	earliest := refused.GetEarliestOffset()
	assert.LessOrEqual(s, earliest, total-kept, "the output that describe names is kept")
	require.Positive(s, earliest)

	// A read begins anywhere in what is kept, and goes on to the end.
	from, at := c.mediaMark(), total-kept/2-3
	c.read(41, lease, id, at)
	var data []byte
	c.eventually("the output to its end", func() bool {
		data = c.output(id, from, at)
		return uint64(len(data)) >= total-at
	})
	assert.Equal(s, string(script.LinesAt(at, int(total-at))), string(data))
	c.read(42, lease, id, total+1)
	assert.Equal(s, reasonInvalid.String(), c.refusal(42).GetReason().String())
}

func checkInput(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Copy(), withLease).GetProcess()
	c.input(50, lease, id, 0, []byte("one two "), false)
	c.input(51, lease, id, 4, []byte("two three"), false)
	c.input(52, lease, id, 100, []byte("gap"), false)
	assert.Equal(s, reasonInvalid.String(), c.refusal(52).GetReason().String())
	c.printed(lease, id, 0, "one two three")
	c.message("the input to be taken", 0, func(m *computerv1alpha1.MediaMessage) bool {
		return m.GetProcessInputTaken().GetProcess() == id && m.GetProcessInputTaken().GetOffset() == 13
	})
	c.input(53, lease, id, 13, nil, true)
	assert.Zero(s, c.exit(id).GetCode())
	c.input(54, lease, id, 13, []byte("late"), false)
	assert.Equal(s, reasonGone.String(), c.refusal(54).GetReason().String())

	quiet := c.starting(lease, script.Wait(), withLease)
	quiet.GetStartProcess().TakesInput = false
	c.input(55, lease, c.must(quiet).GetProcess().GetProcess(), 0, []byte("a"), false)
	assert.Equal(s, reasonInvalid.String(), c.refusal(55).GetReason().String())
}

func checkInputWindow(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	got := c.start(lease, script.Wait(), withLease)
	require.NotZero(s, got.GetInputWindow())
	c.input(60, lease, got.GetProcess(), 0, make([]byte, got.GetInputWindow()), false)
	// What a pipe holds may count as taken, so the window ends within a few of them.
	sent := got.GetInputWindow()
	for id := uint64(61); ; id++ {
		require.Less(s, sent, 8*got.GetInputWindow()+1<<20, "the computer takes input without an end")
		c.input(id, lease, got.GetProcess(), sent, make([]byte, got.GetInputWindow()), false)
		// The piece and the question go over two connections, so the status may be of before the piece.
		var refused *computerv1alpha1.Refusal
		next := sent
		c.eventually("the input to be taken or refused", func() bool {
			refused = c.refusedSoFar(id)
			next = c.must(attaching(lease, got.GetProcess(), "")).GetProcess().GetInputOffset()
			return refused != nil || next > sent
		})
		if refused != nil {
			assert.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY.String(), refused.GetReason().String())
			return
		}
		sent = next
	}
}

func checkNoLease(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Copy(), withLease).GetProcess()
	c.refused(reasonGone, listing("none"))
	c.read(73, "none", id, 0)
	assert.Equal(s, reasonGone.String(), c.refusal(73).GetReason().String())
	c.input(74, "none", id, 0, []byte("no"), false)
	assert.Equal(s, reasonGone.String(), c.refusal(74).GetReason().String())
	c.input(75, lease, id, 0, []byte("yes"), false)
	c.printed(lease, id, 0, "yes")
}

func checkSignal(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Shell(script.Group), withLease).GetProcess()
	c.printed(lease, id, 0, "ready\n")
	c.refused(reasonInvalid, signalling(lease, id, 0))
	c.must(signalling(lease, id, 15))
	assert.Zero(s, c.exit(id).GetCode())
	c.printed(lease, id, 0, "ready\nchild ended\n")
	c.refused(reasonGone, signalling(lease, id, 15))

	waits := c.start(lease, script.Wait(), withLease).GetProcess()
	c.refused(reasonGone, signalling("none", waits, 9))
	c.must(signalling(lease, waits, 9))
	end := c.exit(waits)
	assert.Equal(s, int32(9), end.GetSignal())
	assert.Equal(s, int32(137), end.GetCode())
}

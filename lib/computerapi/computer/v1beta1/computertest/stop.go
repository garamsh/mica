package computertest

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/internal/baseapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/internal/script"
)

const (
	ofSession  = computerv1beta1.Scope_SCOPE_SESSION
	ofComputer = computerv1beta1.Scope_SCOPE_COMPUTER

	reasonHeld   = computerv1beta1.RefusalReason_REFUSAL_REASON_HELD
	reasonHalted = computerv1beta1.RefusalReason_REFUSAL_REASON_HALTED
)

func stopScenarios() []Scenario {
	needsSound := []string{computerapi.CapabilityKeyboard, computerapi.CapabilityMicrophone}
	return []Scenario{
		{Name: "FirstHolderKeeps", Part: PartSession, Covers: []string{"CC-23"}, Needs: needsKeyboard, run: checkHeld},
		{Name: "PersonTakesOver", Part: PartSession, Covers: []string{"CC-24", "CC-25"}, Needs: needsSound, run: checkPerson},
		{Name: "PersonIsStill", Part: PartSession, Covers: []string{"CC-25"}, Needs: needsKeyboard, run: checkStill},
		{Name: "SessionHalt", Part: PartSession, Covers: []string{"CC-26"}, Needs: slices.Concat(needsSound, needsProcess), run: checkSessionHalt},
		{Name: "HaltOfAnotherSession", Part: PartSession, Covers: []string{"CC-26"}, Needs: needsKeyboard, run: checkOtherHalt},
		{Name: "ComputerHalt", Part: PartSession, Covers: []string{"CC-27", "CC-28"}, Needs: needsKeyboard, run: checkComputerHalt},
		{Name: "ComputerHaltByAPerson", Part: PartSession, Covers: []string{"CC-28"}, Needs: needsKeyboard, run: checkPersonHalt},
		{Name: "ComputerHaltOfDetachedProcesses", Part: PartSession, Covers: []string{"CC-27"}, Needs: needsProcess, run: checkDetachedHalt},
		{Name: "HaltOfAPersonsProcess", Part: PartSession, Covers: []string{"CC-27"}, Needs: needsProcess, run: checkPersonsProcess},
		{Name: "HaltOutlivesSleep", Part: PartSession, Covers: []string{"CC-27"}, run: checkHaltAsleep},
		{Name: "HaltOfASleepingComputer", Part: PartSession, Covers: []string{"CC-27"}, Needs: needsProcess, run: checkSleepingHalt},
		{Name: "SessionHaltOfAttachedProcesses", Part: PartSession, Covers: []string{"CC-26"}, Needs: needsProcess, run: checkAttachedHalt},
		{Name: "HaltPastAWaitingRequest", Part: PartSession, Covers: []string{"CC-42"}, Policy: true, run: checkHaltFirst},
		{Name: "ResumeBeforeAnotherHalt", Part: PartSession, Covers: []string{"CC-26", "CC-28"}, Policy: true, run: checkLaterHalt},
		{Name: "SessionResumeBeforeAnotherHalt", Part: PartSession, Covers: []string{"CC-26"}, Needs: needsProcess, Policy: true, run: checkLaterSessionHalt},
		{Name: "ResumeAfterItsHalt", Part: PartSession, Covers: []string{"CC-26"}, Policy: true, run: checkOwnHalt},
		{Name: "ComputerHaltOfBaseCalls", Part: PartSession, Covers: []string{"CC-27", "CC-29"}, run: checkBaseHalt},
		{Name: "HaltWithAFullQueue", Part: PartSession, Covers: []string{"CC-26"}, Needs: needsMicrophone, run: checkHaltNotBlocked},
		{Name: "HaltOfASilentDevice", Part: PartSession, Covers: []string{"CC-26"}, Needs: needsMicrophone, run: checkSilentHalt},
		{Name: "ProcessesOverASleep", Part: PartSession, Covers: []string{"CC-40", "CC-41"}, Needs: needsProcess, run: checkProcessesSleep},
		{Name: "SleepAndWake", Part: PartSession, Covers: []string{"CC-40", "CC-41"}, Needs: needsPointer, run: checkSessionSleep},
	}
}

func holders(capability string, roles ...computerv1beta1.Role) func(*computerv1beta1.ControlEvent) bool {
	return func(e *computerv1beta1.ControlEvent) bool {
		return e.GetHolders().GetCapability() == capability && len(e.GetHolders().GetRoles()) == len(roles) &&
			!slices.ContainsFunc(roles, func(r computerv1beta1.Role) bool { return !slices.Contains(e.GetHolders().GetRoles(), r) })
	}
}

func state(is func(*computerv1beta1.State) bool) func(*computerv1beta1.ControlEvent) bool {
	return func(e *computerv1beta1.ControlEvent) bool { return e.GetState() != nil && is(e.GetState()) }
}

func checkHeld(s *suite) {
	const capability = computerapi.CapabilityKeyboard
	first, second := s.open(s.Agent), s.open(s.OtherAgent)
	lease := first.acquire(capability, agent, controlling).GetLease()
	second.event("the holders", 0, holders(capability, agent))
	second.refused(reasonHeld, acquire(capability, agent, controlling))
	first.refused(reasonHeld, acquire(capability, agent, controlling))
	// The same caller in another session is another client.
	s.open(s.Agent).refused(reasonHeld, acquire(capability, agent, controlling))
	first.done(first.act(lease, typing("mine")))
	from := second.mark()
	first.release(lease)
	second.event("the device to be free", from, holders(capability))
	second.acquire(capability, agent, controlling)
}

func checkPerson(s *suite) {
	c := s.speaks()
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.done(c.act(keyboard, pressing()))
	running := c.begun()
	p := s.open(s.Person)
	lease := p.acquire(computerapi.CapabilityKeyboard, person, controlling).GetLease()
	before := s.describe(s.Person).GetState()
	assert.False(s, before.GetPersonActive(), "a lease alone takes nothing")
	c.done(c.act(keyboard, typing("still the agent's")))

	from := c.mark()
	p.done(p.act(lease, typing("mine")))
	c.ended(running.GetKey(), computerv1beta1.Outcome_OUTCOME_CANCELLED)
	c.neutral(computerapi.CapabilityKeyboard, from)
	c.neutral(computerapi.CapabilityMicrophone, from)
	taken := c.event("the person to be active", from, state((*computerv1beta1.State).GetPersonActive)).GetState()
	assert.Greater(s, taken.GetGeneration(), before.GetGeneration())
	c.refused(reasonHeld, acting(c.act(keyboard, typing("no"))))
	c.refused(reasonHeld, acting(c.speak()))
	assert.Contains(s, c.renew().GetLeases(), keyboard, "the agent keeps its leases")
	c.release(keyboard)
	keyboard = c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.refused(reasonHeld, acting(c.act(keyboard, typing("no"))))

	from = c.mark()
	p.release(lease)
	back := c.event("the person to be gone", from, state(func(st *computerv1beta1.State) bool { return !st.GetPersonActive() })).GetState()
	assert.Greater(s, back.GetGeneration(), taken.GetGeneration())
	c.done(c.act(keyboard, typing("again")))
}

func checkStill(s *suite) {
	c, p := s.open(s.Agent), s.open(s.Person)
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	lease := p.acquire(computerapi.CapabilityKeyboard, person, controlling, still(500*time.Millisecond)).GetLease()
	p.done(p.act(lease, pressing()))
	c.refused(reasonHeld, acting(c.act(keyboard, typing("no"))))
	// The generation rises for the screen too, as when a monitor that has just come up tells its size.
	taken := c.event("the person to be active", 0, state((*computerv1beta1.State).GetPersonActive)).GetState()
	c.event("the person to be still", 0, state(func(st *computerv1beta1.State) bool {
		return !st.GetPersonActive() && st.GetGeneration() > taken.GetGeneration()
	}))
	from := c.mark()
	c.done(c.act(keyboard, pressingKey(keyB)))
	held := c.event("the agent's key to be held", from, func(e *computerv1beta1.ControlEvent) bool {
		return slices.Contains(e.GetKeyboard().GetHeld(), keyB)
	}).GetKeyboard().GetHeld()
	assert.NotContains(s, held, uint32(keyA), "what the person held down does not pass to the agent")
}

func checkOtherHalt(s *suite) {
	c, other := s.open(s.Agent), s.open(s.OtherAgent)
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.done(c.act(keyboard, pressing()))
	other.halt(ofSession, 0)
	c.holdsBoth(keyboard)
}

func checkSessionHalt(s *suite) {
	c := s.speaks()
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	processes := c.acquire(computerapi.CapabilityProcess, agent, 0).GetLease()
	c.done(c.act(keyboard, pressing()))
	waits := c.start(processes, script.Wait(), itself).GetProcess()
	stubborn := c.start(processes, script.Shell(script.Stubborn), withLease).GetProcess()
	c.printed(processes, stubborn, 0, "ready\n")
	running := c.begun()
	other := s.open(s.Person)

	before, from, sent := c.act(keyboard, typing("before")), c.mark(), time.Now()
	starts := c.starting(processes, script.Wait(), withLease)
	epoch := c.epochNow()
	c.halt(ofSession, 0)
	require.Greater(s, c.epochNow(), epoch, "a halt raises the epoch")
	c.ended(running.GetKey(), computerv1beta1.Outcome_OUTCOME_CANCELLED)
	c.neutral(computerapi.CapabilityKeyboard, from)
	c.neutral(computerapi.CapabilityMicrophone, from)
	assert.Equal(s, int32(15), c.exit(waits).GetSignal())
	c.refused(reasonHalted, acting(before))
	c.refused(reasonHalted, acting(c.act(keyboard, typing("halted"))))
	c.refused(reasonHalted, c.starting(processes, script.Wait(), withLease))
	// The process that ignores SIGTERM runs still.
	c.input(80, processes, stubborn, 0, []byte("no"), false)
	assert.Equal(s, reasonHalted.String(), c.refusal(80).GetReason().String())
	c.refused(reasonHalted, signalling(processes, stubborn, 9))
	assert.Zero(s, s.describe(s.Agent).GetState().GetHaltedBy(), "the computer is not halted")
	other.done(other.act(other.acquire(computerapi.CapabilityKeyboard, person, controlling).GetLease(), typing("mine")))
	require.NoError(s, other.conn.Close())

	assert.Equal(s, int32(9), c.exit(stubborn).GetSignal(), "what ignores SIGTERM is killed")
	assert.InDelta(s, 5, time.Since(sent).Seconds(), 2)
	c.resume(ofSession, 0)
	c.refused(reasonHalted, acting(before))
	c.refused(reasonHalted, starts)
	copies := c.start(processes, script.Copy(), withLease).GetProcess()
	c.inputOf(epoch, 83, processes, copies, 0, []byte("sent before the halt"), false)
	assert.Equal(s, reasonHalted.String(), c.refusal(83).GetReason().String())
	c.input(84, processes, copies, 0, []byte("sent after it"), false)
	c.printed(processes, copies, 0, "sent after it")
	s.eventually("the person to be gone", func() bool { return !s.describe(s.Agent).GetState().GetPersonActive() })
	c.done(c.act(keyboard, typing("after")))
}

func checkComputerHalt(s *suite) {
	c, other, p := s.open(s.Agent), s.open(s.OtherAgent), s.open(s.Person)
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	mine := p.acquire(computerapi.CapabilityKeyboard, person, controlling).GetLease()
	c.done(c.act(keyboard, pressing()))
	before, epoch, from := c.act(keyboard, typing("before")), c.epochNow(), c.mark()

	other.halt(ofComputer, agent)
	c.neutral(computerapi.CapabilityKeyboard, from)
	c.event("the epoch to be raised", from, func(e *computerv1beta1.ControlEvent) bool { return e.GetEpochRaised().GetEpoch() > epoch })
	assert.Equal(s, agent.String(), s.describe(s.Agent).GetState().GetHaltedBy().String())
	c.refused(reasonHalted, acting(c.act(keyboard, typing("halted"))))
	p.done(p.act(mine, typing("a person's leases go on")))
	from = c.mark()
	p.release(mine)
	c.event("the person to be gone", from, state(func(st *computerv1beta1.State) bool { return !st.GetPersonActive() }))

	other.resume(ofComputer, agent)
	assert.Zero(s, s.describe(s.Agent).GetState().GetHaltedBy())
	c.refused(reasonHalted, acting(before))
	c.done(c.act(keyboard, typing("after")))

	other.halt(ofComputer, agent)
	p.resume(ofComputer, person)

	c.halt(ofSession, 0)
	c.halt(ofComputer, agent)
	c.resume(ofComputer, agent)
	c.refused(reasonHalted, acting(c.act(keyboard, typing("the session is halted still"))))
	c.resume(ofSession, 0)
	c.done(c.act(keyboard, typing("again")))
}

func checkPersonHalt(s *suite) {
	c, p := s.open(s.Agent), s.open(s.Person)
	keyboard := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	p.halt(ofComputer, person)
	c.event("the computer to be halted", 0, state(func(st *computerv1beta1.State) bool { return st.GetHaltedBy() == person }))
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, resuming(ofComputer, agent))
	c.halt(ofComputer, agent)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, resuming(ofComputer, agent))
	c.refused(reasonHalted, acting(c.act(keyboard, typing("halted"))))
	// A session with no role yet, which says it is a person's.
	s.open(s.Agent).refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, resuming(ofComputer, person))
	p.resume(ofComputer, person)
	c.done(c.act(keyboard, typing("after")))

	c.halt(ofComputer, agent)
	p.halt(ofComputer, person)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, resuming(ofComputer, agent))
	p.resume(ofComputer, person)
}

func checkDetachedHalt(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	left := c.start(lease, script.Wait(), itself).GetProcess()
	require.NoError(s, c.conn.Close())
	p, mine := s.runs(s.Person, person)
	persons := p.start(mine, script.Wait(), itself).GetProcess()

	other := s.open(s.OtherAgent)
	other.halt(ofComputer, agent)
	later, again := s.runs(s.Agent, agent)
	later.refused(reasonHalted, later.starting(again, script.Wait(), withLease))
	other.resume(ofComputer, agent)
	s.eventually("the process of a session that is over to end", func() bool {
		return later.must(attaching(again, left, "")).GetProcess().GetEnd() != nil
	})
	assert.Nil(s, p.must(attaching(mine, persons, "")).GetProcess().GetEnd(), "a person's process goes on")
	p.must(signalling(mine, persons, 9))
}

func checkPersonsProcess(s *suite) {
	p, mine := s.runs(s.Person, person)
	id := p.start(mine, script.Copy(), itself).GetProcess()
	// The same caller has a session of the role agent, which is attached to it.
	c, lease := s.runs(s.Person, agent)
	c.must(attaching(lease, id, ""))
	started := c.start(lease, script.Wait(), itself).GetProcess()
	c.halt(ofComputer, agent)
	c.input(81, lease, id, 0, []byte("no"), false)
	assert.Equal(s, reasonHalted.String(), c.refusal(81).GetReason().String())
	c.refused(reasonHalted, signalling(lease, id, 9))
	assert.Equal(s, int32(15), c.exit(started).GetSignal(), "what the agent's session started ends")
	p.input(82, mine, id, 0, []byte("a person's process goes on"), true)
	assert.Zero(s, p.exit(id).GetCode())
	p.printed(mine, id, 0, "a person's process goes on")
	c.resume(ofComputer, agent)
}

func checkHaltAsleep(s *suite) {
	c := s.open(s.Agent)
	c.halt(ofComputer, agent)
	halted := func(when string) {
		assert.Equal(s, agent.String(), s.describe(s.Agent).GetState().GetHaltedBy().String(), when)
	}
	s.power("pause", "Paused")
	halted("asleep")
	s.power("wake", "Running")
	halted("awake again")
	c.resume(ofComputer, agent)
}

func checkSleepingHalt(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Wait(), itself).GetProcess()
	s.power("pause", "Paused")
	c.halt(ofComputer, agent)
	assert.Nil(s, c.must(attaching(lease, id, "")).GetProcess().GetEnd(), "nothing ends in a computer that sleeps")
	s.power("wake", "Running")
	assert.Equal(s, int32(15), c.exit(id).GetSignal())
	c.resume(ofComputer, agent)
}

func checkAttachedHalt(s *suite) {
	starter, first := s.runs(s.Agent, agent)
	id := starter.start(first, script.Copy(), itself).GetProcess()
	leased := starter.start(first, script.Wait(), withLease).GetProcess()
	c, lease := s.runs(s.Agent, agent)
	c.must(attaching(lease, id, ""))
	c.must(attaching(lease, leased, ""))

	c.halt(ofSession, 0)
	c.input(85, lease, id, 0, []byte("no"), false)
	assert.Equal(s, reasonHalted.String(), c.refusal(85).GetReason().String())
	c.refused(reasonHalted, signalling(lease, id, 9))
	starter.input(86, first, id, 0, []byte("goes on"), false)
	starter.printed(first, id, 0, "goes on")
	c.resume(ofSession, 0)

	require.NoError(s, starter.conn.Close())
	// It ends with the lease of the session that started it, so that session is over.
	c.exit(leased)
	c.halt(ofSession, 0)
	assert.Equal(s, int32(15), c.exit(id).GetSignal(), "what a session took over is its own")
	c.resume(ofSession, 0)

	checkReleasedHalt(s)
}

// checkReleasedHalt halts a session that released the lease it attached with: it holds nothing of
// the process, whose starter is over.
func checkReleasedHalt(s *suite) {
	starter, first := s.runs(s.Agent, agent)
	id := starter.start(first, script.Copy(), itself).GetProcess()
	leased := starter.start(first, script.Wait(), withLease).GetProcess()
	observer, watching := s.runs(s.Agent, agent)
	observer.must(attaching(watching, leased, ""))
	observer.must(attaching(watching, id, ""))
	c, lease := s.runs(s.Agent, agent)
	c.must(attaching(lease, id, ""))
	c.release(lease)

	require.NoError(s, starter.conn.Close())
	observer.exit(leased)
	c.halt(ofSession, 0)
	observer.input(87, watching, id, 0, []byte("goes on"), false)
	observer.printed(watching, id, 0, "goes on")
	c.resume(ofSession, 0)
}

func checkHaltFirst(s *suite) {
	s.need(s.Delayed != nil, "Delayed")
	c := s.open(s.Agent)
	answers := s.Delayed(Right{Action: computerapi.ActionResume})
	s.Cleanup(answers)
	resumes := c.send(resuming(ofComputer, agent))
	c.halt(ofSession, 0)
	c.halt(ofComputer, agent)
	answers()
	c.answer(resumes)
	c.resume(ofComputer, agent)
	c.resume(ofSession, 0)
}

func checkLaterHalt(s *suite) {
	s.need(s.Delayed != nil, "Delayed")
	c, other := s.open(s.Agent), s.open(s.OtherAgent)
	c.halt(ofComputer, agent)
	answers := s.Delayed(Right{Action: computerapi.ActionResume})
	s.Cleanup(answers)
	resumes := c.send(resuming(ofComputer, agent))
	// Its answer says that the Resume before it arrived.
	c.halt(ofSession, 0)
	other.halt(ofComputer, agent)
	answers()
	assert.Equal(s, reasonHalted.String(), c.answer(resumes).GetRefusal().GetReason().String())
	assert.Equal(s, agent.String(), s.describe(s.Agent).GetState().GetHaltedBy().String(), "the later halt stands")
	c.resume(ofComputer, agent)
	c.resume(ofSession, 0)
}

func checkLaterSessionHalt(s *suite) {
	s.need(s.Delayed != nil, "Delayed")
	c := s.open(s.Agent)
	answers := s.Delayed(Right{Action: computerapi.ActionProcess})
	s.Cleanup(answers)
	acquires := c.send(acquire(computerapi.CapabilityProcess, agent, 0))
	c.halt(ofSession, 0)
	resumes := c.send(resuming(ofSession, 0))
	c.halt(ofSession, 0)
	answers()
	lease := c.answer(acquires).GetAcquired().GetLease()
	assert.Equal(s, reasonHalted.String(), c.answer(resumes).GetRefusal().GetReason().String())
	c.refused(reasonHalted, c.starting(lease, script.Wait(), withLease))
	c.resume(ofSession, 0)
	c.start(lease, script.Wait(), withLease)
}

func checkOwnHalt(s *suite) {
	s.need(s.Delayed != nil, "Delayed")
	c := s.open(s.Agent)
	answers := s.Delayed(Right{Action: computerapi.ActionHalt})
	s.Cleanup(answers)
	halts, resumes := c.send(halting(ofComputer, agent)), c.send(resuming(ofComputer, agent))
	// A computer that does not wait has the time to resume first.
	s.sleep(100 * time.Millisecond)
	answers()
	assert.NotNil(s, c.answer(halts).GetHalted())
	assert.NotNil(s, c.answer(resumes).GetResumed())
	assert.Zero(s, s.describe(s.Agent).GetState().GetHaltedBy(), "the resume came after the halt")
}

func checkBaseHalt(s *suite) {
	c := s.open(s.Agent)
	run := func(cred Credential) *http.Response {
		resp := s.do(cred, http.MethodPost, "exec", strings.NewReader(s.marshal(baseapi.Exec{Command: script.Wait()})))
		require.Equal(s, http.StatusOK, resp.StatusCode)
		return resp
	}
	running, persons := run(s.OtherAgent), run(s.Person)
	c.halt(ofComputer, agent)
	_, exit := s.lines(running.Body)
	if exit != nil {
		assert.NotZero(s, exit.Code, "a command that was ended is no success")
	}
	body := s.marshal(baseapi.Exec{Command: script.Echo("no")})
	s.problem(s.Agent, http.MethodPost, "exec", body, http.StatusConflict, computerapi.ProblemHalted)
	start := s.marshal(baseapi.TerminalStart{Command: script.Copy(), Size: baseapi.Size{Rows: 24, Columns: 80}}) + "\n"
	s.problem(s.Agent, http.MethodPost, "terminal", start, http.StatusConflict, computerapi.ProblemHalted)
	printed, _ := s.exec(s.Person, script.Echo("yes"))
	assert.Equal(s, "yes\n", printed["stdout"], "a person's calls go on")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = persons.Body.Read(make([]byte, 1))
	}()
	select {
	case <-ended:
		assert.Fail(s, "the halt ended a person's call")
	case <-time.After(200 * time.Millisecond):
	}
	_ = persons.Body.Close()
	c.resume(ofComputer, agent)
	printed, _ = s.exec(s.Agent, script.Echo("again"))
	assert.Equal(s, "again\n", printed["stdout"])
}

func checkHaltNotBlocked(s *suite) {
	c := s.speaks()
	keys := []string{c.begun().GetKey()}
	for range c.most - 1 {
		a := c.speak()
		c.must(acting(a))
		keys = append(keys, a.GetKey())
	}
	sent := time.Now()
	c.halt(ofSession, 0)
	assert.Less(s, time.Since(sent), time.Second, "a halt waits for no action")
	for _, key := range keys {
		c.ended(key, computerv1beta1.Outcome_OUTCOME_CANCELLED)
	}
}

func checkSilentHalt(s *suite) {
	s.need(s.StallDevice != nil, "StallDevice")
	c := s.speaks()
	a, from, sent := c.begun(), c.mark(), time.Now()
	s.StallDevice(computerapi.CapabilityMicrophone)
	c.halt(ofSession, 0)
	assert.Less(s, time.Since(sent), time.Second, "a halt waits for no device")
	c.ended(a.GetKey(), computerv1beta1.Outcome_OUTCOME_UNCERTAIN)
	assert.False(s, c.neutral(computerapi.CapabilityMicrophone, from).GetConfirmed())
}

func checkSessionSleep(s *suite) {
	c := s.looks(s.Agent, agent)
	first := c.frame(0, 0)
	from := c.mark()
	s.power("pause", "Paused")
	c.event("the computer to sleep", from, state(func(st *computerv1beta1.State) bool {
		return st.GetPower() == computerv1beta1.Power_POWER_ASLEEP
	}))
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_ASLEEP, acting(c.click(first.GetObservation())))
	assert.Contains(s, c.renew().GetLeases(), c.pointer, "a lease goes on through sleep")

	from, seen := c.mark(), c.mediaMark()
	if slices.Contains(s.capabilities(), computerapi.CapabilityKeyboard) {
		c.acquire(computerapi.CapabilityKeyboard, agent, controlling)
	} else {
		s.power("wake", "Running")
	}
	awake := c.event("the computer to wake", from, state(func(st *computerv1beta1.State) bool {
		return st.GetPower() == computerv1beta1.Power_POWER_RUNNING
	})).GetState()
	assert.Greater(s, awake.GetGeneration(), first.GetHeader().GetGeneration(), "a wake raises the generation")
	c.neutral(computerapi.CapabilityPointer, from)
	reason := computerv1beta1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN
	s.eventually("the pointer's driver to be connected again", func() bool {
		reason = c.ask(acting(c.click(first.GetObservation()))).GetRefusal().GetReason()
		return reason != computerv1beta1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN
	})
	assert.Equal(s, computerv1beta1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE.String(), reason.String())
	fresh := c.frame(first.GetObservation(), awake.GetGeneration())
	assert.True(s, fresh.GetFrame().GetWhole())
	if old := first.GetFrame().GetSlot(); old != nil {
		c.message("the old pool to be closed", seen, func(m *computerv1beta1.MediaMessage) bool { return m.GetPoolClosed().GetPool() == old.GetPool() })
		assert.NotEqual(s, old.GetPool(), fresh.GetFrame().GetSlot().GetPool())
	}
	c.clickAwake(fresh)
}

// clickAwake clicks on a frame from after a wake. Each device that comes back raises the generation again,
// so a click that is refused as stale or is cancelled is done on the next frame, and the generation has to
// have gone up past the one it named.
func (c *looking) clickAwake(seen *computerv1beta1.MediaEvent) {
	c.Helper()
	for {
		click := c.click(seen.GetObservation())
		if why := c.ask(acting(click)).GetRefusal(); why != nil {
			require.Equal(c, computerv1beta1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE.String(), why.GetReason().String())
		} else if end := c.event("the end of the click", 0, endOf(click.GetKey())).GetActionEnd(); end.GetOutcome() != computerv1beta1.Outcome_OUTCOME_CANCELLED {
			require.Equal(c, computerv1beta1.Outcome_OUTCOME_DONE.String(), end.GetOutcome().String(), "%s", end.GetDetail())
			return
		}
		raised := c.event("the generation to go up again", 0, state(func(st *computerv1beta1.State) bool {
			return st.GetGeneration() > seen.GetHeader().GetGeneration()
		})).GetState().GetGeneration()
		seen = c.frame(seen.GetObservation(), raised)
	}
}

func checkProcessesSleep(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Copy(), itself).GetProcess()
	c.input(90, lease, id, 0, []byte("before "), false)
	c.printed(lease, id, 0, "before ")
	from := c.mark()
	s.power("pause", "Paused")
	c.event("the computer to sleep", from, state(func(st *computerv1beta1.State) bool {
		return st.GetPower() == computerv1beta1.Power_POWER_ASLEEP
	}))
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_ASLEEP, c.starting(lease, script.Echo("asleep"), itself))
	assert.Contains(s, c.renew().GetLeases(), lease, "a lease goes on through sleep")

	from = c.mark()
	c.acquire(computerapi.CapabilityProcess, agent, 0)
	awake := c.event("the computer to wake", from, state(func(st *computerv1beta1.State) bool {
		return st.GetPower() == computerv1beta1.Power_POWER_RUNNING
	})).GetState()
	assert.Greater(s, awake.GetGeneration(), c.welcome.GetState().GetGeneration(), "a wake raises the generation")
	assert.Equal(s, computerv1beta1.Power_POWER_RUNNING.String(), s.describe(s.Agent).GetState().GetPower().String())
	c.input(91, lease, id, uint64(len("before ")), []byte("after"), true)
	assert.Zero(s, c.exit(id).GetCode())
	c.printed(lease, id, 0, "before after")
}

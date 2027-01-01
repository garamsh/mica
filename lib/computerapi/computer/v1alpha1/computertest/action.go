package computertest

import (
	"fmt"
	"slices"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

func actionScenarios() []Scenario {
	needsElements := []string{computerapi.CapabilityElements}
	return []Scenario{
		{Name: "OneEnd", Part: PartSession, Covers: []string{"CC-14", "CC-15"}, Needs: needsKeyboard, run: checkOneEnd},
		{Name: "Key", Part: PartSession, Covers: []string{"CC-16"}, Needs: needsKeyboard, run: checkKey},
		{Name: "Expiry", Part: PartSession, Covers: []string{"CC-17"}, Needs: needsKeyboard, run: checkExpiry},
		{Name: "ExpiryInTheQueue", Part: PartSession, Covers: []string{"CC-17"}, Needs: needsMicrophone, run: checkQueueExpiry},
		{Name: "Observation", Part: PartSession, Covers: []string{"CC-18"}, Needs: needsPointer, run: checkObservation},
		{Name: "ObservationHolds", Part: PartSession, Covers: []string{"CC-18"}, Needs: needsPointer, run: checkObservationHolds},
		{Name: "Elements", Part: PartSession, Covers: []string{"CC-18"}, Needs: needsElements, run: checkElements},
		{Name: "TreeForThePointer", Part: PartSession, Covers: []string{"CC-18", "CC-19"}, Needs: append(needsElements, needsPointer...), run: checkTreeForThePointer},
		{Name: "Unchanged", Part: PartSession, Covers: []string{"CC-19"}, Needs: needsPointer, run: checkUnchanged},
		{Name: "Busy", Part: PartSession, Covers: []string{"CC-20"}, Needs: needsMicrophone, run: checkBusy},
		{Name: "UncertainWhenTheDeviceEnds", Part: PartSession, Covers: []string{"CC-21"}, Needs: needsMicrophone, run: checkDeviceEnds},
		{Name: "DeviceEnds", Part: PartSession, Covers: []string{"CC-47"}, Needs: needsPointer, run: checkMonitorEnds},
		{Name: "UncertainWhenTheComputerSleeps", Part: PartSession, Covers: []string{"CC-21"}, Needs: needsMicrophone, run: checkSleepsUnderAction},
		{Name: "Speak", Part: PartSession, Covers: []string{"CC-22"}, Needs: needsMicrophone, run: checkSpeak},
		{Name: "SpeakCancelled", Part: PartSession, Covers: []string{"CC-15", "CC-22"}, Needs: needsMicrophone, run: checkSpeakCancelled},
	}
}

func checkOneEnd(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	first, second := c.act(lease, typing("one")), c.act(lease, typing("two"))
	c.must(acting(first))
	c.must(acting(second))
	end := c.ended(first.GetKey(), computerv1alpha1.Outcome_OUTCOME_DONE)
	assert.Equal(s, uint32(3), end.GetApplied().GetKeyboard().GetTextBytes())
	c.ended(second.GetKey(), computerv1alpha1.Outcome_OUTCOME_DONE)
	_, one := c.saw(0, endOf(first.GetKey()))
	_, two := c.saw(0, endOf(second.GetKey()))
	assert.Less(s, one, two, "actions run in the order they were accepted")
	// The renewal's answer comes after everything the actions had to send.
	c.renew()
	assert.Equal(s, 1, c.ends(first.GetKey()), "an action ends once")

	refused := c.act(lease, typing(""))
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, acting(refused))
	c.renew()
	assert.Zero(s, c.ends(refused.GetKey()), "a refused action has no end")
}

func checkKey(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	a := c.act(lease, typing("once"))
	assert.False(s, c.must(acting(a)).GetAccepted().GetRepeated())
	c.ended(a.GetKey(), computerv1alpha1.Outcome_OUTCOME_DONE)
	// The key is looked at before the expiry.
	again := proto.CloneOf(a)
	again.ExpiresNs = 1
	assert.True(s, c.must(acting(again)).GetAccepted().GetRepeated())
	c.eventually("the end to be sent again", func() bool { return c.ends(a.GetKey()) == 2 })
	other := c.act(lease, typing("other"))
	other.Key = a.GetKey()
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, acting(other))
	other.Key = ""
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, acting(other))
}

func checkExpiry(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	for ns, reason := range map[uint64]computerv1alpha1.RefusalReason{
		0:                               computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID,
		c.welcome.GetNowNs():            computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED,
		c.now() + uint64(2*time.Minute): computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID,
	} {
		a := c.act(lease, typing("a"))
		a.ExpiresNs = ns
		c.refused(reason, acting(a))
	}
}

// speaking is a client that speaks: a lease on the microphone and the format it uses.
type speaking struct {
	*session
	lease  string
	most   uint32
	format *microphonev1alpha1.Format
	ahead  uint64
}

func (s *suite) speaks() *speaking {
	s.Helper()
	d := s.capability(computerapi.CapabilityMicrophone).GetMicrophone()
	c := s.open(s.Agent)
	c.openMedia()
	got := c.acquire(computerapi.CapabilityMicrophone, agent, controlling)
	require.NotZero(s, got.GetMaxPending())
	return &speaking{session: c, lease: got.GetLease(), most: got.GetMaxPending(), format: d.GetFormats()[0], ahead: d.GetMaxAhead()}
}

func (c *speaking) speak() *computerv1alpha1.Act {
	return c.act(c.lease, &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: c.format}}})
}

// sound sends samples of silence for a Speak.
func (c *speaking) sound(id uint64, key string, position, samples uint64, last bool) {
	c.Helper()
	require.NoError(c, c.media.conn.Send(&computerv1alpha1.MediaRequest{Id: id, Request: &computerv1alpha1.MediaRequest_MicrophoneSound{MicrophoneSound: &computerv1alpha1.MicrophoneSound{
		Action: key, Epoch: c.epochNow(), Sound: &microphonev1alpha1.Sound{Position: position, Samples: make([]byte, samples*2*uint64(c.format.GetChannels())), Last: last},
	}}}))
}

// begun is a Speak that was heard to have begun.
func (c *speaking) begun() *computerv1alpha1.Act {
	c.Helper()
	a := c.speak()
	c.must(acting(a))
	c.sound(10, a.GetKey(), 0, min(uint64(c.format.GetRate()), c.ahead), false)
	c.event("a Speak's progress", 0, func(e *computerv1alpha1.ControlEvent) bool {
		return e.GetActionProgress().GetKey() == a.GetKey() && e.GetActionProgress().GetApplied().GetMicrophone().GetHeard() > 0
	})
	return a
}

func checkQueueExpiry(s *suite) {
	c := s.speaks()
	running := c.begun()
	late := c.speak()
	late.ExpiresNs = c.now() + uint64(300*time.Millisecond)
	c.must(acting(late))
	s.sleep(400 * time.Millisecond)
	c.cancel(running.GetKey())
	assert.Zero(s, c.ended(late.GetKey(), computerv1alpha1.Outcome_OUTCOME_EXPIRED).GetApplied().GetMicrophone().GetHeard())
}

func checkBusy(s *suite) {
	c := s.speaks()
	c.begun()
	for range c.most - 1 {
		c.must(acting(c.speak()))
	}
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, acting(c.speak()))
}

func checkDeviceEnds(s *suite) {
	s.need(s.EndDevice != nil, "EndDevice")
	c := s.speaks()
	a, waits := c.begun(), c.speak()
	c.must(acting(waits))
	from := c.mark()
	s.EndDevice(computerapi.CapabilityMicrophone)
	c.ended(a.GetKey(), computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	c.ended(waits.GetKey(), computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	assert.False(s, c.neutral(computerapi.CapabilityMicrophone, from).GetConfirmed(), "a device that ended confirms nothing")
	assert.Equal(s, 1, c.ends(a.GetKey()))
}

func checkMonitorEnds(s *suite) {
	s.need(s.EndDevice != nil, "EndDevice")
	for role, cred := range map[computerv1alpha1.Role]Credential{agent: s.Agent, person: s.Person} {
		c := s.looks(cred, role)
		first := c.frame(0, 0)
		from := c.mark()
		s.EndDevice(computerapi.CapabilityMonitor)
		c.event("the generation to go up", from, state(func(st *computerv1alpha1.State) bool {
			return st.GetGeneration() > first.GetHeader().GetGeneration()
		}))
		c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, acting(c.click(first.GetObservation())))
		// The device may be back already.
		again := c.ask(acquire(computerapi.CapabilityMonitor, role, watching))
		if why := again.GetRefusal(); why != nil {
			assert.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN.String(), why.GetReason().String())
		}
		assert.Subset(s, c.renew().GetLeases(), []string{c.monitor.GetLease(), c.pointer}, "leases go on")

		fresh := c.frame(first.GetObservation(), first.GetHeader().GetGeneration()+2)
		assert.True(s, fresh.GetFrame().GetWhole(), "the first frame of a device that is back is whole")
		if old := first.GetFrame().GetSlot(); old != nil {
			c.message("the old pool to be closed", 0, func(m *computerv1alpha1.MediaMessage) bool { return m.GetPoolClosed().GetPool() == old.GetPool() })
			assert.NotEqual(s, old.GetPool(), fresh.GetFrame().GetSlot().GetPool())
		}
		c.done(c.click(fresh.GetObservation()))
		require.NoError(s, c.conn.Close())
		s.eventually("no person to be active", func() bool { return !s.describe(s.Agent).GetState().GetPersonActive() })
	}
}

func checkSleepsUnderAction(s *suite) {
	c := s.speaks()
	a, waits := c.begun(), c.speak()
	c.must(acting(waits))
	s.power("pause", "Paused")
	c.ended(a.GetKey(), computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	c.ended(waits.GetKey(), computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	s.power("wake", "Running")
}

func checkSpeak(s *suite) {
	c := s.speaks()
	a := c.speak()
	c.must(acting(a))
	piece := uint64(c.format.GetRate() / 20)
	c.sound(11, a.GetKey(), 0, piece, false)
	c.sound(12, a.GetKey(), piece*3, piece, false)
	assert.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID.String(), c.refusal(12).GetReason().String(), "a piece that leaves a gap")
	c.sound(13, a.GetKey(), piece, c.ahead+piece, false)
	assert.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY.String(), c.refusal(13).GetReason().String(), "a piece too far ahead")
	c.sound(14, a.GetKey(), piece, piece, true)
	assert.Equal(s, 2*piece, c.ended(a.GetKey(), computerv1alpha1.Outcome_OUTCOME_DONE).GetApplied().GetMicrophone().GetHeard())
	c.sound(15, a.GetKey(), 2*piece, piece, false)
	assert.Equal(s, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE.String(), c.refusal(15).GetReason().String(), "a piece after the end")
}

func checkSpeakCancelled(s *suite) {
	c := s.speaks()
	a := c.begun()
	c.cancel(a.GetKey())
	heard := c.ended(a.GetKey(), computerv1alpha1.Outcome_OUTCOME_CANCELLED).GetApplied().GetMicrophone().GetHeard()
	assert.NotZero(s, heard, "the end says how much was heard")
	assert.Less(s, heard, min(uint64(c.format.GetRate()), c.ahead))
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, cancelling("none"))
}

// looking is a client that watches the monitor and controls the pointer.
type looking struct {
	*session
	monitor *computerv1alpha1.Acquired
	pointer string
}

func (s *suite) looks(cred Credential, role computerv1alpha1.Role) *looking {
	s.Helper()
	c := s.open(cred)
	c.openMedia()
	return &looking{session: c, monitor: c.acquire(computerapi.CapabilityMonitor, role, watching), pointer: c.acquire(computerapi.CapabilityPointer, role, controlling).GetLease()}
}

// click is a click decided from an observation.
func (c *looking) click(observation uint64) *computerv1alpha1.Act {
	a := c.act(c.pointer, c.clicking())
	a.Observation = observation
	return a
}

func (c *session) resize(width, height uint32) {
	c.Helper()
	lease := c.acquire(computerapi.CapabilityMonitor, agent, controlling).GetLease()
	c.done(c.act(lease, &monitorv1alpha1.Action{Action: &monitorv1alpha1.Action_Resize{Resize: &monitorv1alpha1.Resize{Size: &monitorv1alpha1.Size{Width: width, Height: height}}}}))
	c.release(lease)
}

func checkObservation(s *suite) {
	const required, stale = computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED, computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE
	c := s.looks(s.Agent, agent)
	c.refused(required, acting(c.click(0)))
	c.refused(required, acting(c.click(1<<60)))
	first := c.frame(0, 0)
	end := c.done(c.click(first.GetObservation()))
	assert.True(s, proto.Equal(s.ClickAt, end.GetApplied().GetPointer().GetPosition()), "the pointer is at %v", end.GetApplied().GetPointer().GetPosition())
	for _, action := range []*pointerv1alpha1.Action{
		{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: leftButton}}},
		{Action: &pointerv1alpha1.Action_Release{Release: &pointerv1alpha1.Release{Button: leftButton}}},
	} {
		c.done(c.act(c.pointer, action))
	}
	outside := c.click(first.GetObservation())
	outside.GetPointer().GetClick().At = &pointerv1alpha1.Position{X: first.GetFrame().GetSize().GetWidth(), Y: 0}
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, acting(outside))

	size := first.GetFrame().GetSize()
	c.resize(size.GetWidth(), size.GetHeight())
	c.refused(stale, acting(c.click(first.GetObservation())))
	fresh := c.frame(first.GetObservation(), first.GetHeader().GetGeneration()+1)
	c.done(c.click(fresh.GetObservation()))
}

func checkObservationHolds(s *suite) {
	c := s.looks(s.Agent, agent)
	first := c.frame(0, 0)
	begun, last := time.Now(), first
	for range 150 {
		a := c.click(last.GetObservation())
		c.done(a)
		last = c.frameShowing(a.GetKey(), last.GetObservation())
	}
	s.sleep(time.Until(begun.Add(3 * time.Second)))
	require.Equal(s, first.GetHeader().GetGeneration(), last.GetHeader().GetGeneration())
	c.done(c.click(first.GetObservation()))
}

func checkElements(s *suite) {
	c := s.open(s.Agent)
	c.openMedia()
	c.acquire(computerapi.CapabilityElements, agent, watching)
	lease := c.acquire(computerapi.CapabilityElements, agent, controlling).GetLease()
	tree := c.message("a tree", 0, func(m *computerv1alpha1.MediaMessage) bool { return m.GetEvent().GetTree() != nil }).GetEvent()
	require.NotZero(s, tree.GetObservation())
	seen := map[uint32]bool{0: true}
	for _, n := range tree.GetTree().GetNodes() {
		assert.True(s, seen[n.GetParent()], "the parent of %d comes before it", n.GetId())
		assert.False(s, seen[n.GetId()], "the id %d is named once", n.GetId())
		seen[n.GetId()] = true
	}
	require.NotEmpty(s, tree.GetTree().GetNodes())
	focus := func(node uint32, observation uint64) *computerv1alpha1.Act {
		a := c.act(lease, &elementsv1alpha1.Action{Node: node, Action: &elementsv1alpha1.Action_Focus{Focus: &elementsv1alpha1.Focus{}}})
		a.Observation = observation
		return a
	}
	node := tree.GetTree().GetNodes()[0].GetId()
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED, acting(focus(node, 0)))
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, acting(focus(1<<31, tree.GetObservation())))
	last := focus(node, tree.GetObservation())
	// Not every element takes the keyboard, and a button that is shown is there to be used.
	if i := slices.IndexFunc(tree.GetTree().GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetRole() == "button" && !n.GetDisabled() }); i >= 0 {
		last.Action = &computerv1alpha1.Act_Elements{Elements: &elementsv1alpha1.Action{
			Node: tree.GetTree().GetNodes()[i].GetId(), Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}},
		}}
	}
	c.done(last)
}

func checkTreeForThePointer(s *suite) {
	c := s.looks(s.Agent, agent)
	c.acquire(computerapi.CapabilityElements, agent, watching)
	tree := c.message("a tree", 0, func(m *computerv1alpha1.MediaMessage) bool { return m.GetEvent().GetTree() != nil }).GetEvent().GetObservation()
	size := c.frame(0, 0).GetFrame().GetSize()
	outside := c.click(tree)
	outside.GetPointer().GetClick().At = &pointerv1alpha1.Position{X: size.GetWidth(), Y: 0}
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, acting(outside))
	a := c.click(tree)
	end := c.done(a)
	assert.True(s, proto.Equal(s.ClickAt, end.GetApplied().GetPointer().GetPosition()), "the pointer is at %v", end.GetApplied().GetPointer().GetPosition())
	if s.capability(computerapi.CapabilityPointer).GetPointer().GetChecksUnchanged() {
		// The tree was read before the click changed what is there.
		c.frameShowing(a.GetKey(), tree)
		c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, acting(c.checked(tree)))
	}
}

// checked is a click that is refused when what it is on has changed.
func (c *looking) checked(observation uint64) *computerv1alpha1.Act {
	a := c.click(observation)
	at := a.GetPointer().GetClick().GetAt()
	a.GetPointer().Unchanged = &monitorv1alpha1.Rect{X: at.GetX(), Y: at.GetY(), Width: 1, Height: 1}
	return a
}

func checkUnchanged(s *suite) {
	c := s.looks(s.Agent, agent)
	first := c.frame(0, 0)
	if !s.capability(computerapi.CapabilityPointer).GetPointer().GetChecksUnchanged() {
		c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, acting(c.checked(first.GetObservation())))
		return
	}
	a := c.checked(first.GetObservation())
	c.done(a)
	// What the click changed is on the screen once a frame shows it.
	after := c.frameShowing(a.GetKey(), first.GetObservation())
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, acting(c.checked(first.GetObservation())))
	late := 0
	for n := range 400 {
		if n%20 == 0 {
			c.renew()
		}
		s.sleep(30 * time.Millisecond)
		b := c.checked(after.GetObservation())
		why := c.ask(acting(b)).GetRefusal()
		if why == nil {
			c.ended(b.GetKey(), computerv1alpha1.Outcome_OUTCOME_DONE)
			after = c.frameShowing(b.GetKey(), after.GetObservation())
			continue
		}
		late++
		c.mu.Lock()
		told := ""
		var last *computerv1alpha1.MediaEvent
		for _, m := range c.media.messages {
			e := m.GetEvent()
			if e.GetFrame() == nil {
				continue
			}
			last = e
			if e.GetObservation()+3 > after.GetObservation() {
				told += fmt.Sprintf("  seq %d obs %d happened %d causes %d skipped %d damage %v\n", e.GetHeader().GetSequence(), e.GetObservation(), e.GetHeader().GetHappenedNs(), len(e.GetHeader().GetCauses()), e.GetFrame().GetSkipped(), e.GetFrame().GetDamage())
			}
		}
		c.mu.Unlock()
		fmt.Printf("MEASURE click %d refused %v after obs %d:\n%s", n, why.GetReason(), after.GetObservation(), told)
		after = last
	}
	fmt.Printf("MEASURE unchanged: %d of 400 refused\n", late)
}

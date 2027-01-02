package computerfake

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

// devices are the capabilities that are devices, in the order describe lists them.
var devices = []string{
	computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard,
	computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone, computerapi.CapabilityElements,
}

func deviceName(capability string) string {
	name, _, _ := strings.Cut(capability, "/")
	return name
}

// controllable answers whether a device takes actions.
func controllable(capability string) bool { return capability != computerapi.CapabilitySpeaker }

type device struct {
	name string
	// held is the lease that controls the device in each role.
	held    map[computerv1alpha1.Role]*lease
	queue   []*action
	running *action
	// restarts is when the device's program, which ended, is there again; zero while it runs.
	restarts time.Time
	// stalled says that the program answers nothing, and unanswered is when it was asked to stop.
	stalled    bool
	unanswered time.Time
}

// action is one accepted Act.
type action struct {
	s       *session
	lease   *lease
	act     *computerv1alpha1.Act
	expires time.Time
	end     *computerv1alpha1.ActionEnd
	ended   time.Time

	// The sound of a Speak, counted in samples: received, heard, and whether the last came.
	received, heard uint64
	last            bool
	fed             time.Time
	told            time.Time
}

func (a *action) speak() *microphonev1alpha1.Speak { return a.act.GetMicrophone().GetSpeak() }

// act checks an action and queues it.
func (c *Computer) act(s *session, id uint64, r *computerv1alpha1.Act) {
	refuse := func(reason computerv1alpha1.RefusalReason, why string) { s.refuse(id, reason, why) }
	now := time.Now()
	for key, a := range s.acts {
		if a.end != nil && now.Sub(a.ended) > keyMemory {
			delete(s.acts, key)
		}
	}
	if r.GetKey() == "" || len(r.GetKey()) > maxKeyBytes {
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "key is required, at most 128 bytes")
		return
	}
	if a := s.acts[r.GetKey()]; a != nil && !c.faults[faultRepeatsAKey] {
		if !sameAction(a.act, r) {
			refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, "")
			return
		}
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Accepted{Accepted: &computerv1alpha1.Accepted{Repeated: true}}})
		if a.end != nil {
			c.sendEnd(a)
		}
		return
	}
	l := s.leases[r.GetLease()]
	if l == nil {
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
		return
	}
	d := c.devices[l.capability]
	if !l.control || capabilityOf(r) != l.capability {
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the lease does not control the action's device")
		return
	}
	expires := c.made.Add(time.Duration(r.GetExpiresNs()))
	switch {
	case s.halted || r.GetEpoch() != s.epoch || (c.haltedBy != 0 && l.role == agent):
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
		return
	case c.power != computerv1alpha1.Power_POWER_RUNNING:
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
		return
	case !d.restarts.IsZero():
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
		return
	case l.role == agent && !c.personSince.IsZero():
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_HELD, "a person has the devices")
		return
	case r.GetExpiresNs() == 0 || expires.Sub(now) > maxValidity:
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "expires_ns is required, at most a minute ahead")
		return
	case !now.Before(expires) && !c.faults[faultTakesLateActions]:
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, "")
		return
	}
	if reason, why := c.checkAction(s, l, r); reason != 0 {
		refuse(reason, why)
		return
	}
	waiting := 0
	for _, a := range s.acts {
		if a.lease == l && a.end == nil {
			waiting++
		}
	}
	if waiting >= maxPending && !c.faults[faultQueueGrows] {
		refuse(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "")
		return
	}
	a := &action{s: s, lease: l, act: proto.CloneOf(r), expires: expires}
	s.acts[r.GetKey()] = a
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Accepted{Accepted: &computerv1alpha1.Accepted{}}})
	if l.role == person {
		c.personActs()
	}
	d.queue = append(d.queue, a)
	c.pump(d, now)
}

func capabilityOf(r *computerv1alpha1.Act) string {
	switch r.GetAction().(type) {
	case *computerv1alpha1.Act_Monitor:
		return computerapi.CapabilityMonitor
	case *computerv1alpha1.Act_Pointer:
		return computerapi.CapabilityPointer
	case *computerv1alpha1.Act_Keyboard:
		return computerapi.CapabilityKeyboard
	case *computerv1alpha1.Act_Microphone:
		return computerapi.CapabilityMicrophone
	case *computerv1alpha1.Act_Elements:
		return computerapi.CapabilityElements
	}
	return ""
}

// observed answers the observation r names, or why it does not do. An element is named in a tree, and
// a position in a frame or a tree.
func (c *Computer) observed(s *session, l *lease, r *computerv1alpha1.Act, element bool) (*observation, computerv1alpha1.RefusalReason) {
	i := slices.IndexFunc(s.observed, func(o *observation) bool { return o.id == r.GetObservation() })
	if i < 0 || (element && s.observed[i].frame) || (c.faults[faultPointsInAFrameAlone] && !element && !s.observed[i].frame) {
		if c.faults[faultNeedsNoObservation] {
			return &observation{size: [2]int{c.desk.width, c.desk.height}, nodes: maxNodes}, 0
		}
		if r.GetObservation() != 0 && r.GetObservation() <= s.lastObs && i < 0 {
			if c.faults[faultTakesStaleObservations] {
				return &observation{size: [2]int{c.desk.width, c.desk.height}, nodes: maxNodes}, 0
			}
			return nil, computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE
		}
		return nil, computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED
	}
	o := s.observed[i]
	oldest := c.generation
	if l.role == person {
		oldest = c.solid
	}
	if (o.generation < oldest || (!o.frame && time.Since(o.sent) > treeMemory)) && !c.faults[faultTakesStaleObservations] {
		return nil, computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE
	}
	return o, 0
}

// checkAction answers why the device cannot do r, or 0.
func (c *Computer) checkAction(s *session, l *lease, r *computerv1alpha1.Act) (computerv1alpha1.RefusalReason, string) {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	switch a := r.GetAction().(type) {
	case *computerv1alpha1.Act_Monitor:
		size := a.Monitor.GetResize().GetSize()
		if size.GetWidth() < minSide || size.GetHeight() < minSide || size.GetWidth() > maxWidth || size.GetHeight() > maxHeight {
			return invalid, "the size is out of range"
		}
	case *computerv1alpha1.Act_Pointer:
		return c.checkPointer(s, l, r, a.Pointer)
	case *computerv1alpha1.Act_Keyboard:
		switch k := a.Keyboard.GetAction().(type) {
		case *keyboardv1alpha1.Action_Press:
			if !validKey(k.Press.GetKey().GetCode()) || !utf8.ValidString(k.Press.GetKey().GetText()) {
				return invalid, "no such key"
			}
		case *keyboardv1alpha1.Action_Release:
			if !validKey(k.Release.GetCode()) {
				return invalid, "no such key"
			}
		case *keyboardv1alpha1.Action_Type:
			if n := len(k.Type.GetText()); n == 0 || n > maxTextBytes {
				return invalid, "the text is empty or too long"
			}
		default:
			return invalid, "the action is empty"
		}
	case *computerv1alpha1.Act_Microphone:
		f := a.Microphone.GetSpeak().GetFormat()
		if a.Microphone.GetSpeak() == nil {
			return invalid, "the action is empty"
		}
		if f.GetRate() != soundRate || f.GetChannels() != 1 {
			return computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such format"
		}
	case *computerv1alpha1.Act_Elements:
		if a.Elements.GetAction() == nil {
			return invalid, "the action is empty"
		}
		o, reason := c.observed(s, l, r, true)
		if reason != 0 {
			return reason, ""
		}
		if n := int(a.Elements.GetNode()); n < 1 || n > o.nodes {
			return invalid, "the tree has no such node"
		}
	}
	return 0, ""
}

func (c *Computer) checkPointer(s *session, l *lease, r *computerv1alpha1.Act, a *pointerv1alpha1.Action) (computerv1alpha1.RefusalReason, string) {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	var at *pointerv1alpha1.Position
	needs := true
	button := buttons[0]
	switch p := a.GetAction().(type) {
	case *pointerv1alpha1.Action_Move:
		at = p.Move.GetTo()
	case *pointerv1alpha1.Action_Click:
		at, button = p.Click.GetAt(), p.Click.GetButton()
		if p.Click.GetCount() > 3 {
			return invalid, "a click is at most three"
		}
	case *pointerv1alpha1.Action_Scroll:
		at = p.Scroll.GetAt()
	case *pointerv1alpha1.Action_Press:
		needs, button = false, p.Press.GetButton()
	case *pointerv1alpha1.Action_Release:
		needs, button = false, p.Release.GetButton()
	default:
		return invalid, "the action is empty"
	}
	if !slices.Contains(buttons, button) {
		return invalid, "no such button"
	}
	if !needs && a.GetUnchanged() == nil {
		return 0, ""
	}
	if needs && at == nil {
		return invalid, "the position is required"
	}
	o, reason := c.observed(s, l, r, false)
	if reason != 0 {
		return reason, ""
	}
	if needs && (int(at.GetX()) >= o.size[0] || int(at.GetY()) >= o.size[1]) {
		return invalid, "the position is outside what was observed"
	}
	if u := a.GetUnchanged(); u != nil && c.desk.changedSince(o.serial, rect{int(u.GetX()), int(u.GetY()), int(u.GetWidth()), int(u.GetHeight())}) {
		return computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, "the region changed"
	}
	return 0, ""
}

// pump does the queued actions of d whose turn it is.
func (c *Computer) pump(d *device, now time.Time) {
	if d.stalled {
		return
	}
	for {
		if a := d.running; a != nil {
			c.hear(a, now)
			if a.end == nil {
				return
			}
			d.running = nil
		}
		if len(d.queue) == 0 || c.power != computerv1alpha1.Power_POWER_RUNNING {
			return
		}
		a := d.queue[0]
		d.queue = d.queue[1:]
		if !now.Before(a.expires) && !c.faults[faultTakesLateActions] {
			c.end(a, computerv1alpha1.Outcome_OUTCOME_EXPIRED, nil, "")
			continue
		}
		if a.speak() != nil {
			a.fed, a.told = now, now
			d.running = a
			continue
		}
		c.do(d, a)
	}
}

// hear gives programs the sound of a Speak at its pace.
func (c *Computer) hear(a *action, now time.Time) {
	due := uint64(now.Sub(a.fed) * soundRate / time.Second)
	if due > 0 {
		a.fed = a.fed.Add(time.Duration(due) * time.Second / soundRate)
		a.heard = min(a.heard+due, a.received)
	}
	if a.last && a.heard == a.received {
		c.end(a, computerv1alpha1.Outcome_OUTCOME_DONE, heard(a), "")
		return
	}
	if now.Sub(a.told) >= 50*time.Millisecond && a.heard > 0 {
		a.told = now
		a.s.leaseEvent(a.lease, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ActionProgress{ActionProgress: &computerv1alpha1.ActionProgress{
			Key: a.act.GetKey(), Applied: heard(a),
		}}}, true, "", causeOf(a))
	}
}

func heard(a *action) *computerv1alpha1.Applied {
	return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Microphone{Microphone: &microphonev1alpha1.Applied{Heard: a.heard}}}
}

func causeOf(a *action) *computerv1alpha1.Cause {
	return &computerv1alpha1.Cause{Cause: &computerv1alpha1.Cause_Action{Action: a.act.GetKey()}}
}

// do does an action that takes no time.
func (c *Computer) do(d *device, a *action) {
	applied := &computerv1alpha1.Applied{}
	desk := &c.desk
	desk.begin()
	switch r := a.act.GetAction().(type) {
	case *computerv1alpha1.Act_Monitor:
		size := r.Monitor.GetResize().GetSize()
		desk.resize(int(size.GetWidth()), int(size.GetHeight()))
		applied.Applied = &computerv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: desk.size()}}
		c.shown(a)
		c.raise(true)
		c.tellState()
		c.end(a, computerv1alpha1.Outcome_OUTCOME_DONE, applied, "")
		return
	case *computerv1alpha1.Act_Pointer:
		c.point(r.Pointer)
		applied.Applied = &computerv1alpha1.Applied_Pointer{Pointer: &pointerv1alpha1.Applied{Position: desk.position()}}
	case *computerv1alpha1.Act_Keyboard:
		k := &keyboardv1alpha1.Applied{}
		switch r := r.Keyboard.GetAction().(type) {
		case *keyboardv1alpha1.Action_Press:
			desk.press(r.Press.GetKey().GetCode(), r.Press.GetKey().GetText())
		case *keyboardv1alpha1.Action_Release:
			desk.keys = slices.DeleteFunc(desk.keys, func(code uint32) bool { return code == r.Release.GetCode() })
		case *keyboardv1alpha1.Action_Type:
			desk.write(desk.text + r.Type.GetText())
			k.TextBytes = uint32(len(r.Type.GetText()))
		}
		applied.Applied = &computerv1alpha1.Applied_Keyboard{Keyboard: k}
	case *computerv1alpha1.Act_Elements:
		c.element(r.Elements)
		applied.Applied = &computerv1alpha1.Applied_Elements{Elements: &elementsv1alpha1.Applied{}}
	}
	c.shown(a)
	c.end(a, computerv1alpha1.Outcome_OUTCOME_DONE, applied, "")
	c.tellDevice(d)
}

func (c *Computer) point(a *pointerv1alpha1.Action) {
	desk := &c.desk
	to := func(p *pointerv1alpha1.Position) { desk.x, desk.y = int(p.GetX()), int(p.GetY()) }
	switch r := a.GetAction().(type) {
	case *pointerv1alpha1.Action_Move:
		to(r.Move.GetTo())
	case *pointerv1alpha1.Action_Press:
		if !slices.Contains(desk.held, r.Press.GetButton()) {
			desk.held = append(desk.held, r.Press.GetButton())
		}
	case *pointerv1alpha1.Action_Release:
		desk.held = slices.DeleteFunc(desk.held, func(b uint32) bool { return b == r.Release.GetButton() })
	case *pointerv1alpha1.Action_Click:
		left := rect{desk.x, desk.y, 1, 1}
		to(r.Click.GetAt())
		if c.drawsLate {
			desk.fill(left, [3]byte{0x40, 0x40, 0x40})
			desk.fill(rect{desk.x, desk.y, 1, 1}, [3]byte{0xff, 0xff, 0xff})
			time.AfterFunc(lateDraw, c.drawLate)
			return
		}
		for range max(r.Click.GetCount(), 1) {
			desk.click()
		}
	case *pointerv1alpha1.Action_Scroll:
		to(r.Scroll.GetAt())
		desk.click()
	}
}

func (c *Computer) element(a *elementsv1alpha1.Action) {
	desk := &c.desk
	switch r := a.GetAction().(type) {
	case *elementsv1alpha1.Action_Invoke:
		if a.GetNode() == nodeButton {
			desk.x, desk.y = desk.button().x, desk.button().y
			desk.click()
		}
	case *elementsv1alpha1.Action_SetValue:
		if a.GetNode() == nodeText {
			desk.write(r.SetValue.GetValue())
		}
	case *elementsv1alpha1.Action_Focus:
	}
}

// lateDraw is how long after the pointer's move a program draws for a click, where it draws late.
const lateDraw = time.Millisecond

func (c *Computer) drawLate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.desk.begin()
	c.desk.click()
	c.shown(nil)
}

// shown hands what an action, or no action, changed on the desk to every watch.
func (c *Computer) shown(a *action) {
	damage := c.desk.damage()
	if len(damage) == 0 {
		return
	}
	for _, s := range c.sessions {
		for _, l := range s.leases {
			if l.watch != nil {
				l.watch.changed(damage)
				if a != nil && s == a.s {
					l.watch.causes = append(l.watch.causes, a.act.GetKey())
				}
			}
		}
	}
	c.changed.Broadcast()
}

func (c *Computer) end(a *action, outcome computerv1alpha1.Outcome, applied *computerv1alpha1.Applied, detail string) {
	if a.end != nil {
		return
	}
	a.end = &computerv1alpha1.ActionEnd{Key: a.act.GetKey(), Outcome: outcome, Applied: applied, Detail: detail}
	a.ended = time.Now()
	c.sendEnd(a)
	if c.faults[faultEndsTwice] {
		c.sendEnd(a)
	}
}

func (c *Computer) sendEnd(a *action) {
	o := a.end.GetOutcome()
	guest := o == computerv1alpha1.Outcome_OUTCOME_DONE || o == computerv1alpha1.Outcome_OUTCOME_FAILED || a.end.GetApplied() != nil
	a.s.leaseEvent(a.lease, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ActionEnd{ActionEnd: a.end}}, guest, "", causeOf(a))
}

func (c *Computer) cancel(s *session, id uint64, key string) {
	a := s.acts[key]
	if a == nil {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such action")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_CancelTaken{CancelTaken: &computerv1alpha1.CancelTaken{}}})
	if d := c.devices[a.lease.capability]; d != nil {
		c.cancelActions(d, func(other *action) bool { return other == a })
		c.pump(d, time.Now())
	}
}

// endActions ends every accepted action of d.
func (c *Computer) endActions(d *device, outcome computerv1alpha1.Outcome) {
	c.endThose(d, outcome, func(*action) bool { return true })
}

// cancelActions ends the accepted actions of d that in answers for.
func (c *Computer) cancelActions(d *device, in func(*action) bool) {
	c.endThose(d, computerv1alpha1.Outcome_OUTCOME_CANCELLED, in)
}

func (c *Computer) endThose(d *device, outcome computerv1alpha1.Outcome, in func(*action) bool) {
	d.queue = slices.DeleteFunc(d.queue, func(a *action) bool {
		if !in(a) {
			return false
		}
		var applied *computerv1alpha1.Applied
		if a.speak() != nil {
			applied = heard(a)
		}
		c.end(a, outcome, applied, "")
		return true
	})
	if a := d.running; a != nil && in(a) {
		d.running = nil
		c.end(a, outcome, heard(a), "")
	}
}

// neutral has d let everything go.
func (c *Computer) neutral(d *device) {
	if !controllable(d.name) {
		return
	}
	if !c.faults[faultKeepsKeysHeld] {
		c.desk.letGo(d.name)
	}
	c.tellNeutral(d, true)
	c.tellDevice(d)
}

func (c *Computer) tellNeutral(d *device, confirmed bool) {
	for _, s := range c.sessions {
		s.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_DeviceNeutral{DeviceNeutral: &computerv1alpha1.DeviceNeutral{Capability: d.name, Confirmed: confirmed}}}, "neutral "+d.name)
	}
}

// tellDevice sends the state of a pointer or keyboard to those who hold it.
func (c *Computer) tellDevice(d *device) {
	for _, l := range d.held {
		e := &computerv1alpha1.ControlEvent{}
		switch d.name {
		case computerapi.CapabilityPointer:
			e.Event = &computerv1alpha1.ControlEvent_Pointer{Pointer: &pointerv1alpha1.State{Position: c.desk.position(), Held: slices.Clone(c.desk.held)}}
		case computerapi.CapabilityKeyboard:
			e.Event = &computerv1alpha1.ControlEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{Held: slices.Clone(c.desk.keys)}}
		default:
			return
		}
		l.s.leaseEvent(l, e, true, "device "+l.id)
	}
}

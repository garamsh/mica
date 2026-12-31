package session

import (
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

const (
	// maxPending is how many actions of a lease may be accepted and not ended (CC-20).
	maxPending  = 16
	maxValidity = time.Minute
	// keyMemory is how long a key is remembered after its action ended, and maxKeys how many a session
	// has at once: above two hundred actions a second (CC-16).
	keyMemory = time.Minute
	maxKeys   = 1 << 14
	// maxCode is the highest evdev code.
	maxCode = 0x2ff
	// pumpAgain is how long an action waits that its device could not take yet.
	pumpAgain = 10 * time.Millisecond
)

// action is one accepted Act, kept until its key is forgotten.
type action struct {
	s       *Session
	lease   *lease
	key     string
	digest  [sha256.Size]byte
	expires time.Time
	// act is what the device has to do, until it was handed over. id is its ID there and generation
	// the one it was handed over in; both are 0 while it waits.
	act        *computerv1alpha1.Act
	id         uint64
	generation uint64
	// tree is what the device calls the tree that names the action's node, and speak how far a Speak got,
	// until it ended.
	tree  uint64
	speak *speaking
	// guest says that the end is the guest's word.
	guest bool
	end   *computerv1alpha1.ActionEnd
	ended time.Time
}

func causeOf(a *action) *computerv1alpha1.Cause {
	return &computerv1alpha1.Cause{Cause: &computerv1alpha1.Cause_Action{Action: a.key}}
}

// actionDigest is the same for two actions that ask for the same thing (CC-16).
func actionDigest(r *computerv1alpha1.Act) ([sha256.Size]byte, error) {
	r = proto.CloneOf(r)
	r.Epoch, r.ExpiresNs = 0, 0
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	return sha256.Sum256(data), err
}

// act checks an action and hands it to its device.
func (s *Session) act(id uint64, r *computerv1alpha1.Act) {
	sum, err := actionDigest(r)
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.ended {
		return
	}
	s.forgetKeys()
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	switch have := s.acts[r.GetKey()]; {
	case err != nil:
		s.refuse(id, invalid, "the request cannot be encoded")
		return
	case r.GetKey() == "" || len(r.GetKey()) > maxKeyBytes:
		s.refuse(id, invalid, "key is required, at most 128 bytes")
		return
	case have != nil && have.digest != sum:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED, "")
		return
	case have != nil:
		s.accepted(id, true)
		if have.end != nil {
			s.tellEnd(have)
		}
		return
	}
	l := s.leases[r.GetLease()]
	if refused := s.refusedAct(l, r); refused != nil {
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	d := s.c.device(l.capability)
	a := &action{s: s, lease: l, key: r.GetKey(), digest: sum, expires: s.c.made.Add(time.Duration(r.GetExpiresNs())), act: r, speak: s.c.speak(r)}
	if tree, named := s.seen.treeOf(r.GetObservation()); named {
		a.tree = tree.id
	}
	if l.role == rolePerson {
		s.c.personActs()
	}
	if d.settling == nil && len(d.queue) == 0 {
		switch err := s.c.perform(d, a); {
		case errors.Is(err, devices.ErrBusy):
			s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "")
			return
		case err != nil && !errors.Is(err, devices.ErrDown):
			s.refuse(id, invalid, err.Error())
			return
		}
	}
	s.acts[a.key] = a
	l.pending++
	s.accepted(id, false)
	if a.id == 0 {
		d.queue = append(d.queue, a)
		s.c.pump(d)
	}
	if l.role == rolePerson {
		s.c.settlePerson()
	}
}

func (s *Session) accepted(id uint64, repeated bool) {
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_Accepted{Accepted: &computerv1alpha1.Accepted{Repeated: repeated}}})
}

// forgetKeys forgets the actions that ended long enough ago.
func (s *Session) forgetKeys() {
	for len(s.endedActs) > 0 && time.Since(s.endedActs[0].ended) > keyMemory {
		a := s.endedActs[0]
		s.endedActs = s.endedActs[1:]
		delete(s.acts, a.key)
		s.c.forgetAction(a)
	}
}

func (c *Computer) forgetAction(a *action) {
	if c.on != nil && c.on.acts[a.id] == a {
		delete(c.on.acts, a.id)
	}
}

// refusedAct answers why r is not done under l, or nil.
func (s *Session) refusedAct(l *lease, r *computerv1alpha1.Act) *computerv1alpha1.Refusal {
	c := s.c
	if l == nil {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
	}
	if !l.control || capabilityOf(r) != l.capability {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the lease does not control the action's device")
	}
	now, expires := c.nowNS(), r.GetExpiresNs()
	switch {
	case s.stops(l, r.GetEpoch()):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	case c.power == asleep:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP, "")
	case !c.device(l.capability).up:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
	case l.role != c.has() && l.role == roleAgent:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HELD, "a person has the devices")
	case expires == 0 || expires > now+uint64(maxValidity):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "expires_ns is required, at most a minute ahead")
	case expires <= now:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, "")
	}
	var refused *computerv1alpha1.Refusal
	switch a := r.GetAction().(type) {
	case *computerv1alpha1.Act_Monitor:
		refused = c.checkMonitor(a.Monitor)
	case *computerv1alpha1.Act_Pointer:
		refused = s.checkPointer(l, r.GetObservation(), a.Pointer)
	case *computerv1alpha1.Act_Keyboard:
		refused = c.checkKeyboard(a.Keyboard)
	case *computerv1alpha1.Act_Microphone:
		refused = c.checkMicrophone(a.Microphone)
	case *computerv1alpha1.Act_Elements:
		refused = s.checkElements(l, r.GetObservation(), a.Elements)
	}
	switch {
	case refused != nil:
		return refused
	case l.pending >= maxPending:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "")
	case len(s.acts) >= maxKeys:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "too many keys of the last minute are remembered")
	}
	return nil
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

func invalidAct(why string) *computerv1alpha1.Refusal {
	return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, why)
}

func (c *Computer) checkMonitor(a *monitorv1alpha1.Action) *computerv1alpha1.Refusal {
	largest := c.device(computerapi.CapabilityMonitor).detail.GetMonitor().GetMaxSize()
	size := a.GetResize().GetSize()
	switch {
	case a.GetResize() == nil:
		return invalidAct("the action is empty")
	case largest == nil:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the monitor's size is fixed")
	case size.GetWidth() == 0 || size.GetHeight() == 0 || size.GetWidth() > largest.GetWidth() || size.GetHeight() > largest.GetHeight():
		return invalidAct("the size is out of range")
	}
	return nil
}

func (c *Computer) checkKeyboard(a *keyboardv1alpha1.Action) *computerv1alpha1.Refusal {
	most := int(c.device(computerapi.CapabilityKeyboard).detail.GetKeyboard().GetMaxTextBytes())
	key := func(code uint32) *computerv1alpha1.Refusal {
		if code == 0 || code > maxCode {
			return invalidAct("no such key")
		}
		return nil
	}
	switch k := a.GetAction().(type) {
	case *keyboardv1alpha1.Action_Press:
		if len(k.Press.GetKey().GetText()) > most {
			return invalidAct("the key's text is too long")
		}
		return key(k.Press.GetKey().GetCode())
	case *keyboardv1alpha1.Action_Release:
		return key(k.Release.GetCode())
	case *keyboardv1alpha1.Action_Type:
		if n := len(k.Type.GetText()); n == 0 || n > most {
			return invalidAct("the text is empty or too long")
		}
		return nil
	}
	return invalidAct("the action is empty")
}

func (s *Session) checkPointer(l *lease, observation uint64, a *pointerv1alpha1.Action) *computerv1alpha1.Refusal {
	c := s.c
	buttons := c.device(computerapi.CapabilityPointer).detail.GetPointer().GetButtons()
	var at *pointerv1alpha1.Position
	needs, known := true, true
	switch p := a.GetAction().(type) {
	case *pointerv1alpha1.Action_Move:
		at = p.Move.GetTo()
	case *pointerv1alpha1.Action_Click:
		at, known = p.Click.GetAt(), slices.Contains(buttons, p.Click.GetButton())
		if p.Click.GetCount() > 3 {
			return invalidAct("a click is at most three")
		}
	case *pointerv1alpha1.Action_Scroll:
		at = p.Scroll.GetAt()
	case *pointerv1alpha1.Action_Press:
		needs, known = false, slices.Contains(buttons, p.Press.GetButton())
	case *pointerv1alpha1.Action_Release:
		needs, known = false, slices.Contains(buttons, p.Release.GetButton())
	default:
		return invalidAct("the action is empty")
	}
	area := a.GetUnchanged()
	switch {
	case !known:
		return invalidAct("no such button")
	case needs && at == nil:
		return invalidAct("the position is required")
	case area != nil && !c.checksUnchanged():
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the computer has no monitor to compare")
	case !needs && area == nil:
		return nil
	}
	if refused := s.seen.refused(l.role, observation); refused != nil {
		return refused
	}
	// Every frame of the generations that still hold has one size.
	size := s.seen.frameSize
	if isTree(observation) {
		screen := c.device(computerapi.CapabilityMonitor)
		if screen == nil {
			return nil // Only the pointer's driver knows the screen.
		}
		size = screen.detail.GetMonitor().GetSize()
	}
	if needs && (at.GetX() >= size.GetWidth() || at.GetY() >= size.GetHeight()) {
		return invalidAct("the position is outside what was observed")
	}
	if area == nil {
		return nil
	}
	if area.GetWidth() == 0 || area.GetHeight() == 0 ||
		uint64(area.GetX())+uint64(area.GetWidth()) > uint64(size.GetWidth()) || uint64(area.GetY())+uint64(area.GetHeight()) > uint64(size.GetHeight()) {
		return invalidAct("the area is outside what was observed")
	}
	picture, kept := s.seen.pictureOf(observation)
	if kept {
		same, known := c.on.driven.Unchanged(picture, area)
		kept = same && known
	}
	if !kept {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, "the area changed, or may have")
	}
	return nil
}

// perform hands an action to its device. It is called with the computer locked, which is what raises
// the generation, so none is done on another screen than it was decided from.
func (c *Computer) perform(d *device, a *action) error {
	on := c.on
	id := on.latest + 1
	if err := on.driven.Perform(devices.Action{Capability: d.capability, ID: id, Expires: a.expires, Request: a.act, Tree: a.tree}); err != nil {
		return err
	}
	on.latest, on.acts[id] = id, a
	a.id, a.generation, a.act = id, c.generation, nil
	if a.speak != nil {
		c.feed(a)
	}
	return nil
}

// pump hands over what waits for d, in order, as far as the device takes it.
func (c *Computer) pump(d *device) {
	for c.on != nil && c.on.each[d.capability] == d && d.settling == nil && len(d.queue) > 0 {
		a := d.queue[0]
		err := c.perform(d, a)
		if errors.Is(err, devices.ErrDown) || errors.Is(err, devices.ErrBusy) {
			if !time.Now().Before(a.expires) {
				d.queue = d.queue[1:]
				c.endAction(a, &computerv1alpha1.ActionEnd{Outcome: computerv1alpha1.Outcome_OUTCOME_EXPIRED})
				continue
			}
			c.pumpLater(d)
			return
		}
		d.queue = d.queue[1:]
		if err != nil {
			c.endAction(a, &computerv1alpha1.ActionEnd{Outcome: computerv1alpha1.Outcome_OUTCOME_FAILED, Detail: err.Error()})
		}
	}
}

func (c *Computer) pumpLater(d *device) {
	if d.retrying {
		return
	}
	d.retrying = true
	time.AfterFunc(pumpAgain, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		d.retrying = false
		c.pump(d)
	})
}

// endQueued ends what waits for d and in answers for. Nothing of it was done.
func (c *Computer) endQueued(d *device, outcome computerv1alpha1.Outcome, in func(*action) bool) {
	var ended []*action
	d.queue = slices.DeleteFunc(d.queue, func(a *action) bool {
		if in(a) {
			ended = append(ended, a)
			return true
		}
		return false
	})
	for _, a := range ended {
		c.endAction(a, &computerv1alpha1.ActionEnd{Outcome: outcome})
	}
}

// endAction gives an accepted action its one end (CC-15).
func (c *Computer) endAction(a *action, end *computerv1alpha1.ActionEnd) {
	if a.end != nil {
		return
	}
	end.Key = a.key
	a.end, a.ended, a.act, a.speak = end, time.Now(), nil, nil
	a.lease.pending--
	if a.lease.role == rolePerson {
		c.person.acted = a.ended
	}
	if a.s.ended {
		c.forgetAction(a)
		return
	}
	a.s.endedActs = append(a.s.endedActs, a)
	a.s.tellEnd(a)
}

func (s *Session) tellEnd(a *action) {
	s.leaseEvent(a.lease, says{guest: a.guest}, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ActionEnd{ActionEnd: a.end}}, "", causeOf(a))
}

func (s *Session) cancelAct(id uint64, key string) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	a := s.acts[key]
	if a == nil {
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such action")
		return
	}
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_CancelTaken{CancelTaken: &computerv1alpha1.CancelTaken{}}})
	switch {
	case a.end != nil:
	case a.id != 0:
		s.c.on.driven.Cancel(a.id)
	default:
		s.cancelQueued(a)
	}
}

// cancelQueued ends one that waits for its device.
func (s *Session) cancelQueued(a *action) {
	s.c.endQueued(s.c.device(a.lease.capability), computerv1alpha1.Outcome_OUTCOME_CANCELLED, func(other *action) bool { return other == a })
}

// appliedOf is what a driver says an action did, as a client is told it.
func appliedOf(a *driverv1alpha1.Applied) *computerv1alpha1.Applied {
	switch a := a.GetApplied().(type) {
	case *driverv1alpha1.Applied_Monitor:
		return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Monitor{Monitor: a.Monitor}}
	case *driverv1alpha1.Applied_Pointer:
		return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Pointer{Pointer: a.Pointer}}
	case *driverv1alpha1.Applied_Keyboard:
		return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Keyboard{Keyboard: a.Keyboard}}
	case *driverv1alpha1.Applied_Microphone:
		return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Microphone{Microphone: a.Microphone}}
	case *driverv1alpha1.Applied_Elements:
		return &computerv1alpha1.Applied{Applied: &computerv1alpha1.Applied_Elements{Elements: a.Elements}}
	}
	return nil
}

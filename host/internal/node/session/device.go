package session

import (
	"context"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// served are the devices sessions have leases on, in the order describe lists them.
var served = []string{
	computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard,
	computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone, computerapi.CapabilityElements,
}

// controllable answers whether a device takes actions.
func controllable(capability string) bool { return capability != computerapi.CapabilitySpeaker }

// turnedOn is the devices that are on, from TurnOn to TurnOff. It is the Listener of driven, whose
// calls count for nothing after that. c.mu guards it, but in its own methods, which take it.
type turnedOn struct {
	c      *Computer
	driven devices.Computer
	// each is by its capability.
	each map[string]*device
	// acts are the actions driven took, by the ID they have there, until their keys are forgotten.
	acts   map[uint64]*action
	latest uint64
	// size is what the end of a Resize said the screen has. Until the screen is told to have changed,
	// or sizeUntil, a picture of another size is from before it and is left out.
	size      *monitorv1alpha1.Size
	sizeUntil time.Time
}

// oldPictures is how long pictures of the size before a Resize may come after its end.
const oldPictures = time.Second

type device struct {
	capability string
	// detail is what describe answers of it. It is the last there was while its driver is down.
	detail *computerv1alpha1.Capability
	up     bool
	// slept says that the computer slept since its driver was last connected.
	slept bool
	// held is the lease that controls it in each role.
	held map[computerv1alpha1.Role]*lease
	// settling is closed once it was made neutral, and nil while nothing makes it so. What is accepted
	// meanwhile waits in queue, in order, as does what driven cannot take yet.
	settling chan struct{}
	queue    []*action
	retrying bool
	// state is the latest a pointer or a keyboard said of itself.
	state *driverv1alpha1.DriverEvent
}

// TurnOn gives the sessions the devices of driven, whose Listener is the answer. The devices are down
// until it is told that they are up. Another that was on is turned off by the caller before.
func (c *Computer) TurnOn(driven devices.Computer) devices.Listener {
	on := &turnedOn{c: c, driven: driven, each: map[string]*device{}, acts: map[uint64]*action{}}
	for _, capability := range driven.Capabilities() {
		if slices.Contains(served, capability.GetName()) {
			on.each[capability.GetName()] = &device{capability: capability.GetName(), detail: capability, held: map[computerv1alpha1.Role]*lease{}}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return on
	}
	c.on = on
	c.raise(true)
	return on
}

// TurnOff takes the devices from the sessions. Every lease on one is lost, and what was accepted and
// has not ended is uncertain. The caller closes them after it.
func (c *Computer) TurnOff() {
	c.mu.Lock()
	defer c.mu.Unlock()
	on := c.on
	if on == nil {
		return
	}
	for _, d := range on.each {
		c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_UNCERTAIN, func(*action) bool { return true })
		d.up = false
	}
	for _, a := range on.acts {
		c.endAction(a, &computerv1alpha1.ActionEnd{Outcome: computerv1alpha1.Outcome_OUTCOME_UNCERTAIN})
	}
	for s := range c.sessions {
		for _, l := range slices.SortedFunc(maps.Values(s.leases), byID) {
			if on.each[l.capability] != nil {
				s.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_DEVICE_GONE)
			}
		}
	}
	c.on = nil
	c.settlePerson()
	c.settled()
	c.raise(true)
}

// device answers a device that is on, or nil. c.mu is held here and below.
func (c *Computer) device(capability string) *device {
	if c.on == nil {
		return nil
	}
	return c.on.each[capability]
}

// raise begins a new generation (CC-18). One that is solid ends what a person observed too, since the
// screen may be another, and nothing is done any more that waits with a position on it. The others are
// of who may act.
func (c *Computer) raise(solid bool) {
	if solid && c.on != nil {
		for _, d := range c.on.each {
			c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_CANCELLED, func(a *action) bool { return a.act.GetObservation() != 0 })
		}
	}
	c.generation++
	for s := range c.sessions {
		s.seen.present = s.seen.latest + 1
		if solid {
			s.seen.solid = s.seen.present
		}
		for _, l := range s.leases {
			if l.watch != nil {
				l.watch.anew()
			}
		}
	}
	c.tellState()
}

// neutral has d let everything go, and ends what was handed to it. Every session is told once it has
// (CC-26). What is asked for while it does so is covered by it.
func (c *Computer) neutral(d *device) {
	switch {
	case !controllable(d.capability):
		return
	case !d.up:
		c.tellNeutral(d, false)
		return
	case d.settling != nil:
		return
	}
	d.settling = make(chan struct{})
	on := c.on
	go func() {
		confirmed, err := on.driven.Neutral(c.ctx, d.capability)
		c.mu.Lock()
		defer c.mu.Unlock()
		close(d.settling)
		d.settling = nil
		if c.on != on {
			return
		}
		if err != nil && c.ctx.Err() == nil {
			c.log.Error("a device is not made neutral", "device", d.capability, "error", err)
		}
		// One that went down meanwhile was told by that.
		if d.up {
			c.tellNeutral(d, confirmed)
			d.letGo()
		}
		c.settled()
		c.pump(d)
	}()
}

// letGo notes that a device that was made neutral holds nothing, which its driver need not say itself.
func (d *device) letGo() {
	if d.state == nil {
		return
	}
	d.state = proto.CloneOf(d.state)
	d.state.HappenedNs = 0
	if p := d.state.GetPointer(); p != nil {
		p.Held = nil
	}
	if k := d.state.GetKeyboard(); k != nil {
		k.Held = nil
	}
	for _, l := range d.held {
		l.s.tellDevice(l, d)
	}
}

func (c *Computer) tellNeutral(d *device, confirmed bool) {
	if !controllable(d.capability) {
		return
	}
	for s := range c.sessions {
		s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_DeviceNeutral{
			DeviceNeutral: &computerv1alpha1.DeviceNeutral{Capability: d.capability, Confirmed: confirmed},
		}}, "neutral "+d.capability)
	}
}

func (c *Computer) tellHolders(d *device) {
	holders := &computerv1alpha1.Holders{Capability: d.capability, Roles: slices.Sorted(maps.Keys(d.held))}
	for s := range c.sessions {
		s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_Holders{Holders: holders}}, "holders "+d.capability)
	}
}

// hold gives l the control of d, and unhold takes it away (CC-23).
func (c *Computer) hold(d *device, l *lease) {
	d.held[l.role] = l
	c.on.driven.Hold(d.capability, true)
	c.tellHolders(d)
}

func (c *Computer) unhold(d *device, l *lease) {
	if d.held[l.role] != l {
		return
	}
	delete(d.held, l.role)
	c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_CANCELLED, func(a *action) bool { return a.lease == l })
	// What another role holds down stays (CC-12).
	if l.role == c.has() {
		c.neutral(d)
	}
	if len(d.held) == 0 {
		c.on.driven.Hold(d.capability, false)
	}
	c.tellHolders(d)
}

// tellDevice sends l the state of the pointer or the keyboard it controls, where one is known.
func (s *Session) tellDevice(l *lease, d *device, causes ...*computerv1alpha1.Cause) {
	if d.state == nil {
		return
	}
	e := &computerv1alpha1.ControlEvent{}
	switch state := d.state.GetEvent().(type) {
	case *driverv1alpha1.DriverEvent_Pointer:
		e.Event = &computerv1alpha1.ControlEvent_Pointer{Pointer: state.Pointer}
	case *driverv1alpha1.DriverEvent_Keyboard:
		e.Event = &computerv1alpha1.ControlEvent_Keyboard{Keyboard: state.Keyboard}
	default:
		return
	}
	s.leaseEvent(l, says{guest: true, at: d.state.GetHappenedNs()}, e, "device "+l.id, causes...)
}

// causes names the actions of s among those driven has the IDs of (CC-34).
func (on *turnedOn) causes(s *Session, ids []uint64) []*computerv1alpha1.Cause {
	var causes []*computerv1alpha1.Cause
	for _, id := range ids {
		if a := on.acts[id]; a != nil && a.s == s {
			causes = append(causes, causeOf(a))
		}
	}
	return causes
}

// personHold is the hold a person has of every device from their first action on (CC-24, CC-25).
type personHold struct {
	active bool
	// returning is true while the devices are made neutral for an agent to have them again.
	returning bool
	// acted is when the person last did something.
	acted time.Time
	timer *time.Timer
}

// has answers the role that has the devices now.
func (c *Computer) has() computerv1alpha1.Role {
	if c.person.active {
		return rolePerson
	}
	return roleAgent
}

// personActs notes that a person does something, the first time taking every device from the agents.
func (c *Computer) personActs() {
	c.person.acted, c.person.returning = time.Now(), false
	if c.person.active {
		return
	}
	c.person.active = true
	for _, d := range c.on.each {
		c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_CANCELLED, func(*action) bool { return true })
		c.neutral(d)
	}
	c.raise(false)
}

// settlePerson ends a person's hold once no lease of theirs controls a device, or they did nothing for
// as long as their leases say.
func (c *Computer) settlePerson() {
	if c.person.timer != nil {
		c.person.timer.Stop()
	}
	if !c.person.active || c.person.returning {
		return
	}
	still, stays := time.Duration(0), false
	if c.on != nil {
		for _, d := range c.on.each {
			if l := d.held[rolePerson]; l != nil {
				stays, still = stays || l.still == 0, max(still, l.still)
				if l.pending > 0 {
					c.person.acted = time.Now()
				}
			}
		}
	}
	if stays {
		return
	}
	if left := still - time.Since(c.person.acted); left > 0 {
		c.person.timer = time.AfterFunc(left, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.settlePerson()
		})
		return
	}
	c.person.returning = true
	if c.on != nil {
		for _, d := range c.on.each {
			c.neutral(d)
		}
	}
	c.settled()
}

// settled gives the devices back to the agents once none is still being made neutral for that, so
// nothing the person held down passes to one.
func (c *Computer) settled() {
	if !c.person.returning {
		return
	}
	if c.on != nil {
		for _, d := range c.on.each {
			if d.settling != nil {
				return
			}
		}
	}
	c.person.active, c.person.returning = false, false
	c.raise(false)
}

// stopDevices ends what the actions of role do, on the devices that role has now and which in answers
// for.
func (c *Computer) stopDevices(role computerv1alpha1.Role, in func(*device) bool) {
	if c.on == nil || role != c.has() {
		return
	}
	for _, d := range c.on.each {
		if in(d) {
			c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_CANCELLED, func(a *action) bool { return a.lease.role == role })
			c.neutral(d)
		}
	}
}

// changing answers the device a call of the Listener is about, or nil once its computer is turned off
// or for one that no session has. c.mu is held.
func (on *turnedOn) changing(capability string) *device {
	if on.c.on != on {
		return nil
	}
	return on.each[capability]
}

// Progressed implements devices.Listener.
func (on *turnedOn) Progressed(id uint64, applied *driverv1alpha1.Applied) {
	on.c.mu.Lock()
	defer on.c.mu.Unlock()
	a := on.acts[id]
	if on.c.on != on || a == nil || a.end != nil {
		return
	}
	did := appliedOf(applied)
	a.hears(did)
	a.s.leaseEvent(a.lease, says{guest: true}, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_ActionProgress{
		ActionProgress: &computerv1alpha1.ActionProgress{Key: a.key, Applied: did},
	}}, "progress "+a.key, causeOf(a))
}

// Ended implements devices.Listener.
func (on *turnedOn) Ended(e devices.End) {
	c := on.c
	c.mu.Lock()
	defer c.mu.Unlock()
	a := on.acts[e.ID]
	if c.on != on || a == nil || a.end != nil {
		return
	}
	applied := appliedOf(e.Applied)
	size := applied.GetMonitor().GetSize()
	// Resized may have told of it already. It does not of a size that stays the same, nor of one while
	// nobody watches.
	if size != nil && e.Outcome == computerv1alpha1.Outcome_OUTCOME_DONE && a.generation >= c.resized {
		on.size, on.sizeUntil = size, time.Now().Add(oldPictures)
		c.changedScreen()
	}
	a.guest = e.FromGuest
	c.endAction(a, &computerv1alpha1.ActionEnd{Outcome: e.Outcome, Applied: applied, Detail: e.Detail})
}

// State implements devices.Listener.
func (on *turnedOn) State(capability string, e *driverv1alpha1.DriverEvent) {
	on.c.mu.Lock()
	defer on.c.mu.Unlock()
	d := on.changing(capability)
	if d == nil {
		return
	}
	d.state = e
	for _, l := range d.held {
		l.s.tellDevice(l, d, on.causes(l.s, e.GetAfter())...)
	}
}

// WentNeutral implements devices.Listener. The device takes actions again after it is asked to be
// neutral.
func (on *turnedOn) WentNeutral(capability string) {
	on.c.mu.Lock()
	defer on.c.mu.Unlock()
	if d := on.changing(capability); d != nil {
		on.c.neutral(d)
	}
}

// Down implements devices.Listener.
func (on *turnedOn) Down(capability string) {
	c := on.c
	c.mu.Lock()
	defer c.mu.Unlock()
	d := on.changing(capability)
	if d == nil {
		return
	}
	d.up, d.state = false, nil
	if capability == computerapi.CapabilityMonitor {
		on.size = nil
	}
	c.endQueued(d, computerv1alpha1.Outcome_OUTCOME_UNCERTAIN, func(*action) bool { return true })
	c.raise(true)
	c.tellNeutral(d, false)
}

// Up implements devices.Listener.
func (on *turnedOn) Up(capability string) {
	c := on.c
	c.mu.Lock()
	defer c.mu.Unlock()
	d := on.changing(capability)
	if d == nil {
		return
	}
	on.describe()
	d.up = true
	c.raise(true)
	if d.slept {
		// Its driver was connected to anew, which lets everything go (CC-41).
		d.slept = false
		c.tellNeutral(d, true)
	}
	close(c.cameUp)
	c.cameUp = make(chan struct{})
}

// Resized implements devices.Listener.
func (on *turnedOn) Resized(*monitorv1alpha1.Size) {
	c := on.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.on != on {
		return
	}
	on.describe()
	on.size = nil
	c.changedScreen()
}

// changedScreen raises the generation for a screen that has another size.
func (c *Computer) changedScreen() {
	c.raise(true)
	c.resized = c.generation
}

// describe takes up what the devices offer now.
func (on *turnedOn) describe() {
	for _, capability := range on.driven.Capabilities() {
		if d := on.each[capability.GetName()]; d != nil && capability.GetDetail() != nil {
			d.detail = capability
		}
	}
}

// capabilities describes the devices for a client that is on this host or is not.
func (c *Computer) capabilities(onHost bool) []*computerv1alpha1.Capability {
	var all []*computerv1alpha1.Capability
	for _, name := range served {
		d := c.device(name)
		if d == nil {
			continue
		}
		detail := proto.CloneOf(d.detail)
		if p := detail.GetPointer(); p != nil {
			p.ChecksUnchanged = c.checksUnchanged()
		}
		if m := detail.GetMonitor(); m != nil {
			m.Formats = slices.DeleteFunc(m.Formats, func(f monitorv1alpha1.Format) bool { return !readable(f, onHost) })
		}
		if m := detail.GetMicrophone(); m != nil {
			detail.Detail = &computerv1alpha1.Capability_Microphone{Microphone: microphoneOffers(m)}
		}
		all = append(all, detail)
	}
	return all
}

// checksUnchanged answers whether the computer can tell what changed on the screen (CC-19).
func (c *Computer) checksUnchanged() bool { return c.device(computerapi.CapabilityMonitor) != nil }

// whenUp waits until the driver of a device is connected, after a wake.
func (c *Computer) whenUp(ctx context.Context, capability string) {
	for {
		c.mu.Lock()
		d, came := c.device(capability), c.cameUp
		over := d == nil || d.up || c.power == asleep
		c.mu.Unlock()
		if over {
			return
		}
		select {
		case <-came:
		case <-ctx.Done():
			return
		}
	}
}

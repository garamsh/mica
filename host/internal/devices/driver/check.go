package driver

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

const (
	// minSilence and maxSilence are the shortest and the longest a driver may go on without its host
	// (DC-8).
	minSilence = 500 * time.Millisecond
	maxSilence = 5 * time.Second
	// maxSide is the most pixels a picture is wide or high (DC-13).
	maxSide = 16384
	// maxDamage bounds the parts of a frame that changed. One with more is taken as changed whole.
	maxDamage = 256
	// maxDetail bounds a text for a person.
	maxDetail = 1024
	// maxNamed is the most actions an event names as done before it (DC-12), and maxDone bounds those
	// the host remembers that no event named.
	maxNamed = 4096
	maxDone  = 4096
	// maxCode is the highest evdev code of a key or a button, KEY_MAX.
	maxCode = 0x2ff
	// maxPosition is more samples than a stream has, so that a position added to is no lower one.
	maxPosition = 1 << 62
	// pixel is the bytes of a pixel in FORMAT_XRGB8888.
	pixel = 4
	// maxNodes is the highest max_nodes a driver may offer, and maxOffered the most formats or buttons.
	maxNodes   = 16384
	maxOffered = 64
	// maxReading is how long before a tree its reading may have begun (DC-18).
	maxReading = time.Minute
)

// running is an action that has not ended.
type running struct {
	cancelled bool
	// text is the bytes of a Type's text, and samples how far the sound of a Speak that was given goes,
	// for one of its channels.
	text, samples, channels uint64
}

// checker holds what the host knows of a driver and checks what it says against it. It has no lock and
// touches no connection.
type checker struct {
	// relayed says that a Link let the messages through: it left out events nobody watches, and says
	// of an action it has no end of that it is uncertain.
	relayed bool
	kind    string
	memory  *Memory

	// largest is the size no picture is above, in either direction.
	largest *monitorv1alpha1.Size
	// nodes is the most a tree holds.
	nodes uint32
	// epoch is the device's, as the latest stop set it.
	epoch uint64
	// running are the actions whose end nobody was told of yet.
	running map[uint64]*running
	last    uint64
	// done are the actions no event has named yet, the oldest first.
	done []uint64
	// before is set by an event that names as many actions as one may: it stands for every action with
	// a lower ID that had ended too. It is 0 for another event.
	before uint64
	// slots are those the driver may not write: true for one the host has, and false for one whose
	// ReleaseSlot waits to be sent.
	slots map[uint32]bool
	// asked is the latest SendWhole, and sequence the latest event.
	asked, sequence uint64
	watching        bool
	// neutral says that the device let everything go by itself.
	neutral bool
}

func newChecker(kind string, memory *Memory) checker {
	return checker{kind: kind, memory: memory, epoch: 1, running: map[uint64]*running{}, slots: map[uint32]bool{}}
}

func broken(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// Short cuts a text the guest may have written, and keeps nothing of the rest.
func Short(s string) string {
	if len(s) > maxDetail {
		s = strings.Clone(s[:maxDetail])
	}
	return strings.ToValidUTF8(s, "")
}

// ready checks what the device offers, and answers how long it goes on without its host; 0 for one that
// takes no action.
func (c *checker) ready(r *driverv1alpha1.Ready) (time.Duration, error) {
	described := map[string]bool{
		computerapi.CapabilityMonitor:    r.GetMonitor() != nil,
		computerapi.CapabilityPointer:    r.GetPointer() != nil,
		computerapi.CapabilityKeyboard:   r.GetKeyboard() != nil,
		computerapi.CapabilitySpeaker:    r.GetSpeaker() != nil,
		computerapi.CapabilityMicrophone: r.GetMicrophone() != nil,
		computerapi.CapabilityElements:   r.GetElements() != nil,
	}
	if !described[c.kind] {
		return 0, broken("it describes another device than %s", c.kind)
	}
	if m := r.GetMonitor(); m != nil {
		for _, s := range []*monitorv1alpha1.Size{m.GetSize(), m.GetMaxSize()} {
			if s != nil && !c.fits(s, uint64(s.GetWidth())*pixel) {
				return 0, broken("a picture of %dx%d is above %d on a side or does not fit its memory", s.GetWidth(), s.GetHeight(), maxSide)
			}
		}
		if m.GetSize() == nil {
			return 0, broken("its monitor has no size")
		}
		if c.largest = m.GetMaxSize(); c.largest == nil {
			c.largest = m.GetSize()
		}
	}
	for what, n := range map[string]int{
		"formats": max(len(r.GetMonitor().GetFormats()), len(r.GetSpeaker().GetFormats()), len(r.GetMicrophone().GetFormats())),
		"buttons": len(r.GetPointer().GetButtons()),
	} {
		if n > maxOffered {
			return 0, broken("it offers %d %s, above %d", n, what, maxOffered)
		}
	}
	if c.nodes = r.GetElements().GetMaxNodes(); c.nodes > maxNodes {
		return 0, broken("its max_nodes is %d, above %d", c.nodes, maxNodes)
	}
	if c.kind == computerapi.CapabilitySpeaker {
		return 0, nil
	}
	silence := r.GetMaxSilence().AsDuration()
	if err := r.GetMaxSilence().CheckValid(); err != nil || silence < minSilence || silence > maxSilence {
		return 0, broken("its max_silence is %v and not from %v to %v", silence, minSilence, maxSilence)
	}
	return silence, nil
}

// aliveEvery is how long the host waits between two KeepAlives: less than a third of the silence, which
// the contract asks for.
func aliveEvery(silence time.Duration) time.Duration { return silence / 5 }

// fits says whether a picture of the size with rows stride bytes apart is one, and is in a slot.
func (c *checker) fits(s *monitorv1alpha1.Size, stride uint64) bool {
	w, h := uint64(s.GetWidth()), uint64(s.GetHeight())
	return c.memory != nil && w > 0 && h > 0 && w <= maxSide && h <= maxSide &&
		stride >= w*pixel && stride <= c.memory.SlotBytes && stride*(h-1)+w*pixel <= c.memory.SlotBytes
}

// perform notes an action that is given to the driver.
func (c *checker) perform(p *driverv1alpha1.Perform) error {
	if p.GetId() <= c.last {
		return fmt.Errorf("action %d comes after %d", p.GetId(), c.last)
	}
	if of := actionOf(p); of != c.kind {
		return fmt.Errorf("an action of %q is given to %s", of, c.kind)
	}
	c.last = p.GetId()
	c.running[p.GetId()] = &running{
		text:     uint64(len(p.GetKeyboard().GetType().GetText())),
		channels: uint64(max(p.GetMicrophone().GetSpeak().GetFormat().GetChannels(), 1)),
	}
	c.done = append(c.done, p.GetId())
	if len(c.done) > maxDone {
		c.done = slices.Delete(c.done, 0, len(c.done)-maxDone)
	}
	return nil
}

// sound notes samples that are given to a Speak.
func (c *checker) sound(id uint64, s *microphonev1alpha1.Sound) {
	if a := c.running[id]; a != nil {
		a.samples = max(a.samples, s.GetPosition()+uint64(len(s.GetSamples()))/2/a.channels)
	}
}

func actionOf(p *driverv1alpha1.Perform) string {
	switch p.GetAction().(type) {
	case *driverv1alpha1.Perform_Monitor:
		return computerapi.CapabilityMonitor
	case *driverv1alpha1.Perform_Pointer:
		return computerapi.CapabilityPointer
	case *driverv1alpha1.Perform_Keyboard:
		return computerapi.CapabilityKeyboard
	case *driverv1alpha1.Perform_Microphone:
		return computerapi.CapabilityMicrophone
	case *driverv1alpha1.Perform_Elements:
		return computerapi.CapabilityElements
	}
	return ""
}

func (c *checker) watch(w *driverv1alpha1.Watch) error {
	of := ""
	switch w.GetWatch().(type) {
	case *driverv1alpha1.Watch_Off:
		c.watching = false
		return nil
	case *driverv1alpha1.Watch_Monitor:
		of = computerapi.CapabilityMonitor
	case *driverv1alpha1.Watch_Speaker:
		of = computerapi.CapabilitySpeaker
	case *driverv1alpha1.Watch_Elements:
		of = computerapi.CapabilityElements
	}
	if of != c.kind {
		return fmt.Errorf("a watch of %q is given to %s", of, c.kind)
	}
	c.watching = true
	return nil
}

// left answers the actions the driver never ended, the oldest first.
func (c *checker) left() []uint64 {
	ids := slices.Sorted(maps.Keys(c.running))
	clear(c.running)
	return ids
}

// message checks a message and says whether anyone is told of it. It cuts what is only longer than
// the host takes.
func (c *checker) message(m *driverv1alpha1.DriverMessage) (tell bool, err error) {
	switch m := m.GetMessage().(type) {
	case *driverv1alpha1.DriverMessage_Event:
		return c.event(m.Event)
	case *driverv1alpha1.DriverMessage_ActionProgress:
		return true, c.applied(m.ActionProgress.GetId(), m.ActionProgress.GetApplied())
	case *driverv1alpha1.DriverMessage_ActionEnd:
		e := m.ActionEnd
		if err := c.applied(e.GetId(), e.GetApplied()); err != nil {
			return false, err
		}
		switch o := e.GetOutcome(); {
		case o == driverv1alpha1.Outcome_OUTCOME_UNSPECIFIED && !c.relayed:
			return false, broken("action %d ended with no outcome", e.GetId())
		case o < 0 || o > driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH:
			e.Outcome = driverv1alpha1.Outcome_OUTCOME_UNSPECIFIED // One the host does not know (DC-16).
		}
		e.Detail = Short(e.GetDetail())
		return true, nil
	case *driverv1alpha1.DriverMessage_WentNeutral:
		if c.kind == computerapi.CapabilitySpeaker {
			return false, broken("a device that takes no action went neutral")
		}
		if epoch := m.WentNeutral.GetEpoch(); epoch > c.epoch {
			return false, broken("it went neutral in epoch %d, and the latest is %d", epoch, c.epoch)
		} else if epoch < c.epoch {
			return false, nil // A stop came after it.
		}
		// Saying it again says nothing.
		again := c.neutral
		c.neutral = true
		return !again, nil
	case nil:
		return false, nil // One the host does not know (DC-16).
	}
	return false, broken("a second Ready or Fault")
}

// applied checks what an action did, which is of its device, and that the action runs.
func (c *checker) applied(id uint64, a *driverv1alpha1.Applied) error {
	action := c.running[id]
	if action == nil {
		return broken("it says how action %d went, which does not run", id)
	}
	of := ""
	switch a := a.GetApplied().(type) {
	case nil:
		return nil
	case *driverv1alpha1.Applied_Monitor:
		of = computerapi.CapabilityMonitor
		if s := a.Monitor.GetSize(); s != nil && c.kind == of && (s.GetWidth() == 0 || s.GetHeight() == 0 || c.aboveLargest(s)) {
			return broken("the monitor was given a size of %dx%d", s.GetWidth(), s.GetHeight())
		}
	case *driverv1alpha1.Applied_Pointer:
		of = computerapi.CapabilityPointer
		if err := position(a.Pointer.GetPosition()); err != nil {
			return err
		}
	case *driverv1alpha1.Applied_Keyboard:
		of = computerapi.CapabilityKeyboard
		if n := uint64(a.Keyboard.GetTextBytes()); n > action.text {
			return broken("it entered %d bytes of a text of %d", n, action.text)
		}
	case *driverv1alpha1.Applied_Microphone:
		of = computerapi.CapabilityMicrophone
		if n := a.Microphone.GetHeard(); n > action.samples {
			return broken("%d samples were heard of %d", n, action.samples)
		}
	case *driverv1alpha1.Applied_Elements:
		of = computerapi.CapabilityElements
	}
	if of != c.kind {
		return broken("action %d of %s did what one of %s does", id, c.kind, of)
	}
	return nil
}

// aboveLargest says whether a size is above the monitor's largest in a direction.
func (c *checker) aboveLargest(s *monitorv1alpha1.Size) bool {
	return s.GetWidth() > c.largest.GetWidth() || s.GetHeight() > c.largest.GetHeight()
}

// tree checks that a reader of the tree finds each node once, and ends.
func (c *checker) tree(t *elementsv1alpha1.Tree) error {
	if n := len(t.GetNodes()); uint64(n) > uint64(c.nodes) {
		return broken("a tree has %d nodes, above its max_nodes, %d", n, c.nodes)
	}
	if t.GetReadNs() > uint64(maxReading) {
		return broken("the reading of a tree began %d ns before it", t.GetReadNs())
	}
	named := make(map[uint32]struct{}, len(t.GetNodes())+1)
	named[0] = struct{}{}
	for _, n := range t.GetNodes() {
		if _, ok := named[n.GetParent()]; !ok {
			return broken("the parent of node %d does not come before it", n.GetId())
		}
		if _, ok := named[n.GetId()]; ok {
			return broken("the id %d names no node or two", n.GetId())
		}
		named[n.GetId()] = struct{}{}
		if b := n.GetBounds(); b.GetX() >= maxSide || b.GetY() >= maxSide || b.GetWidth() > maxSide || b.GetHeight() > maxSide {
			return broken("node %d is at %d, %d and %d by %d", n.GetId(), b.GetX(), b.GetY(), b.GetWidth(), b.GetHeight())
		}
	}
	return nil
}

func position(p *pointerv1alpha1.Position) error {
	if p.GetX() >= maxSide || p.GetY() >= maxSide {
		return broken("the pointer is at %d, %d", p.GetX(), p.GetY())
	}
	return nil
}

// held checks the keys or buttons a device holds: each is one, and is named once.
func held(codes []uint32) error {
	var there [maxCode + 1]bool
	for _, code := range codes {
		if code > maxCode || there[code] {
			return broken("it holds the code %d, which is none or is held already", code)
		}
		there[code] = true
	}
	return nil
}

func (c *checker) event(e *driverv1alpha1.DriverEvent) (tell bool, err error) {
	if n := e.GetSequence(); n != c.sequence+1 && (!c.relayed || n <= c.sequence) {
		return false, broken("event %d came after %d", e.GetSequence(), c.sequence)
	}
	c.sequence = e.GetSequence()
	if e.GetAnswers() > c.asked {
		return false, broken("an event answers what nobody asked")
	}
	if len(e.GetAfter()) > maxNamed {
		return false, broken("an event names %d actions done before it, above %d", len(e.GetAfter()), maxNamed)
	}
	c.named(e)
	of, whole, watched := "", true, true
	switch o := e.GetEvent().(type) {
	case nil:
		return false, nil
	case *driverv1alpha1.DriverEvent_Frame:
		of, whole = computerapi.CapabilityMonitor, o.Frame.GetWhole()
	case *driverv1alpha1.DriverEvent_Sound:
		of = computerapi.CapabilitySpeaker
		if o.Sound.GetPosition() > maxPosition || len(o.Sound.GetSamples())%2 != 0 {
			err = broken("a sound of %d bytes is at %d", len(o.Sound.GetSamples()), o.Sound.GetPosition())
		}
	case *driverv1alpha1.DriverEvent_Tree:
		of = computerapi.CapabilityElements
		err = c.tree(o.Tree)
	case *driverv1alpha1.DriverEvent_Pointer:
		of, watched = computerapi.CapabilityPointer, false
		err = errors.Join(position(o.Pointer.GetPosition()), held(o.Pointer.GetHeld()))
	case *driverv1alpha1.DriverEvent_Keyboard:
		of, watched = computerapi.CapabilityKeyboard, false
		err = held(o.Keyboard.GetHeld())
	}
	if of != c.kind {
		return false, broken("%s observed what %s does", c.kind, of)
	}
	if err != nil {
		return false, err
	}
	if e.GetAnswers() != 0 && !whole {
		return false, broken("a frame that is not whole answers for a whole one")
	}
	if f := e.GetFrame(); f != nil {
		if err := c.frame(f); err != nil {
			return false, err
		}
	}
	// One that was on its way when the watch was turned off is nobody's.
	return c.watching || !watched, nil
}

// named leaves in e.After the actions no event named before, each once and the oldest first. One the
// host does not know may only be older than it remembers, so it is no reason to end.
func (c *checker) named(e *driverv1alpha1.DriverEvent) {
	full := len(e.GetAfter()) == maxNamed
	c.before = 0
	if len(e.GetAfter()) == 0 {
		return
	}
	says := make(map[uint64]struct{}, len(e.GetAfter()))
	for _, id := range e.GetAfter() {
		says[id] = struct{}{}
	}
	e.After = nil
	c.done = slices.DeleteFunc(c.done, func(id uint64) bool {
		_, named := says[id]
		if named {
			e.After = append(e.After, id)
		}
		return named
	})
	if full && len(e.GetAfter()) > 0 {
		c.before = e.GetAfter()[0]
	}
}

func (c *checker) frame(f *monitorv1alpha1.Frame) error {
	slot := f.GetSlot()
	_, taken := c.slots[slot.GetSlot()]
	switch {
	case slot == nil || f.GetFormat() != monitorv1alpha1.Format_FORMAT_XRGB8888:
		return broken("a frame is not XRGB8888 in a slot")
	case slot.GetPool() != c.memory.Pool:
		return broken("a frame is in pool %d and not %d", slot.GetPool(), c.memory.Pool)
	case slot.GetSlot() >= c.memory.Slots:
		return broken("a frame is in slot %d of %d", slot.GetSlot(), c.memory.Slots)
	case taken:
		return broken("a frame is in slot %d, which the host did not give back", slot.GetSlot())
	case !c.fits(f.GetSize(), uint64(f.GetStride())):
		return broken("a frame of %dx%d in rows of %d bytes does not fit its slot", f.GetSize().GetWidth(), f.GetSize().GetHeight(), f.GetStride())
	}
	w, h := uint64(f.GetSize().GetWidth()), uint64(f.GetSize().GetHeight())
	// A pool is made for the largest.
	if c.aboveLargest(f.GetSize()) {
		return broken("a frame of %dx%d is above the monitor's largest, %dx%d", w, h, c.largest.GetWidth(), c.largest.GetHeight())
	}
	if need := uint64(f.GetStride())*(h-1) + w*pixel; slot.GetLength() < need || slot.GetLength() > c.memory.SlotBytes {
		return broken("a frame has %d bytes and needs %d", slot.GetLength(), need)
	}
	for _, r := range f.GetDamage() {
		if uint64(r.GetX())+uint64(r.GetWidth()) > w || uint64(r.GetY())+uint64(r.GetHeight()) > h {
			return broken("a frame changed outside itself")
		}
	}
	if len(f.GetDamage()) > maxDamage {
		f.Damage = nil
	}
	c.slots[slot.GetSlot()] = true
	return nil
}

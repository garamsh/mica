package driverfake

import (
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// buttons are the evdev codes of a mouse's three.
var buttons = []uint32{0x110, 0x111, 0x112}

// device is what a pointer, a keyboard or the elements are like now.
type device struct {
	x, y          uint32
	buttons, keys []uint32
	value         string
	// full says that the elements show more than a tree holds.
	full  bool
	trees []sentTree
}

// sentTree is the sequence of an event that carried a tree, and when it was sent.
type sentTree struct {
	sequence uint64
	at       time.Time
}

func (v *device) tree(cut bool) *elementsv1alpha1.Tree {
	t := &elementsv1alpha1.Tree{ReadNs: uint64(time.Millisecond), Nodes: []*elementsv1alpha1.Node{
		{Id: 1, Role: "application", Name: "desk"},
		{Id: 2, Parent: 1, Role: "textbox", Name: "text", Value: v.value, Focused: true},
	}}
	if !v.full {
		return t
	}
	for id := uint32(3); id < 2*maxNodes; id++ {
		n := &elementsv1alpha1.Node{Id: id, Parent: 1, Role: "text", Name: strings.Repeat("long ", 4000)}
		if t.Cut = cut && (len(t.Nodes) == maxNodes || proto.Size(t)+proto.Size(n)+16 > maxTreeBytes); t.Cut {
			break
		}
		t.Nodes = append(t.Nodes, n)
	}
	return t
}

func (d *Driver) end(p *perform, outcome driverv1alpha1.Outcome, applied *driverv1alpha1.Applied, detail string) {
	m := &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionEnd{ActionEnd: &driverv1alpha1.ActionEnd{Id: p.msg.GetId(), Outcome: outcome, Applied: applied, Detail: detail}}}
	d.send(m)
	if d.faults[faultEndsTwice] {
		d.send(m)
	}
}

func played(p *perform) *driverv1alpha1.Applied {
	if p.msg.GetMicrophone() == nil {
		return nil
	}
	return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Microphone{Microphone: &microphonev1alpha1.Applied{Heard: p.played}}}
}

func (d *Driver) perform(m *driverv1alpha1.Perform, now time.Time) {
	p := &perform{msg: m, expires: now.Add(m.GetValidFor().AsDuration())}
	switch {
	case wire.UnknownField(m) && !d.faults[faultIgnoresUnknownFields]:
		d.end(p, driverv1alpha1.Outcome_OUTCOME_FAILED, nil, "a field is not known")
	case (m.GetEpoch() != d.epoch || d.deaf) && !d.faults[faultDoesAnOldEpoch]:
		d.end(p, driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH, nil, "")
	default:
		d.queue = append(d.queue, p)
		d.pump(now)
	}
}

func (d *Driver) cancel(id uint64) {
	if d.speaking != nil && d.speaking.msg.GetId() == id {
		p := d.speaking
		d.speaking = nil
		d.end(p, driverv1alpha1.Outcome_OUTCOME_CANCELLED, played(p), "")
		d.changed.Broadcast()
		return
	}
	d.queue = slices.DeleteFunc(d.queue, func(p *perform) bool {
		if p.msg.GetId() != id {
			return false
		}
		d.end(p, driverv1alpha1.Outcome_OUTCOME_CANCELLED, played(p), "")
		return true
	})
}

func (d *Driver) sound(p *perform, s *microphonev1alpha1.Sound) {
	if s.GetPosition() == p.received && !p.last {
		p.received += uint64(len(s.GetSamples()) / 2)
		p.last = s.GetLast()
	}
}

// pump does the actions whose turn it is.
func (d *Driver) pump(now time.Time) {
	for {
		if p := d.speaking; p != nil {
			d.play(p, now)
			if d.speaking != nil {
				return
			}
			d.changed.Broadcast()
		}
		if len(d.queue) == 0 {
			return
		}
		p := d.queue[0]
		d.queue = d.queue[1:]
		if now.After(p.expires) && !d.faults[faultDoesALateAction] {
			d.end(p, driverv1alpha1.Outcome_OUTCOME_EXPIRED, nil, "")
			continue
		}
		if p.msg.GetMicrophone().GetSpeak() != nil && d.kind == computerapi.CapabilityMicrophone {
			p.fed, p.told = now, now
			d.speaking = p
			continue
		}
		applied, why := d.do(p.msg)
		if why != "" {
			d.end(p, driverv1alpha1.Outcome_OUTCOME_FAILED, nil, why)
			continue
		}
		d.after = append(d.after, p.msg.GetId())
		d.end(p, driverv1alpha1.Outcome_OUTCOME_DONE, applied, "")
		if d.acted != nil {
			d.acted(p.msg)
		}
		d.tell()
	}
}

func (d *Driver) play(p *perform, now time.Time) {
	if due := uint64(now.Sub(p.fed) * soundRate / time.Second); due > 0 {
		p.fed = p.fed.Add(time.Duration(due) * time.Second / soundRate)
		p.played = min(p.played+due, p.received)
	}
	if p.last && p.played == p.received {
		d.speaking = nil
		d.end(p, driverv1alpha1.Outcome_OUTCOME_DONE, played(p), "")
		return
	}
	if now.Sub(p.told) >= 50*time.Millisecond && p.played > 0 {
		p.told = now
		d.send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionProgress{ActionProgress: &driverv1alpha1.ActionProgress{Id: p.msg.GetId(), Applied: played(p)}}})
	}
}

// tell sends what an action changed: the state of a pointer or keyboard, or the picture or tree.
func (d *Driver) tell() {
	switch d.kind {
	case computerapi.CapabilityPointer:
		d.event(&driverv1alpha1.DriverEvent{Event: &driverv1alpha1.DriverEvent_Pointer{Pointer: &pointerv1alpha1.State{Position: d.position(), Held: slices.Clone(d.device.buttons)}}})
	case computerapi.CapabilityKeyboard:
		d.event(&driverv1alpha1.DriverEvent{Event: &driverv1alpha1.DriverEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{Held: slices.Clone(d.device.keys)}}})
	default:
		d.observe()
	}
}

func (d *Driver) position() *pointerv1alpha1.Position {
	return &pointerv1alpha1.Position{X: d.device.x, Y: d.device.y}
}

func hold(held []uint32, code uint32) []uint32 {
	if slices.Contains(held, code) {
		return held
	}
	return append(held, code)
}

func letGo(held []uint32, code uint32) []uint32 {
	return slices.DeleteFunc(held, func(c uint32) bool { return c == code })
}

// do does an action that takes no time, or answers why it cannot.
func (d *Driver) do(m *driverv1alpha1.Perform) (*driverv1alpha1.Applied, string) {
	v := &d.device
	switch {
	case d.kind == computerapi.CapabilityMonitor && m.GetMonitor().GetResize() != nil:
		size := m.GetMonitor().GetResize().GetSize()
		if size.GetWidth() < minSide || size.GetHeight() < minSide || size.GetWidth() > maxWidth || size.GetHeight() > maxHeight {
			return nil, "the size is out of range"
		}
		d.screen.resize(int(size.GetWidth()), int(size.GetHeight()))
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: d.screen.size()}}}, ""
	case d.kind == computerapi.CapabilityPointer && m.GetPointer().GetAction() != nil:
		to := func(p *pointerv1alpha1.Position) { v.x, v.y = p.GetX(), p.GetY() }
		switch a := m.GetPointer().GetAction().(type) {
		case *pointerv1alpha1.Action_Move:
			to(a.Move.GetTo())
		case *pointerv1alpha1.Action_Click:
			to(a.Click.GetAt())
		case *pointerv1alpha1.Action_Scroll:
			to(a.Scroll.GetAt())
		case *pointerv1alpha1.Action_Press:
			v.buttons = hold(v.buttons, a.Press.GetButton())
		case *pointerv1alpha1.Action_Release:
			v.buttons = letGo(v.buttons, a.Release.GetButton())
		}
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Pointer{Pointer: &pointerv1alpha1.Applied{Position: d.position()}}}, ""
	case d.kind == computerapi.CapabilityKeyboard && m.GetKeyboard().GetAction() != nil:
		applied := &keyboardv1alpha1.Applied{}
		switch a := m.GetKeyboard().GetAction().(type) {
		case *keyboardv1alpha1.Action_Press:
			v.keys = hold(v.keys, a.Press.GetKey().GetCode())
		case *keyboardv1alpha1.Action_Release:
			v.keys = letGo(v.keys, a.Release.GetCode())
		case *keyboardv1alpha1.Action_Type:
			applied.TextBytes = uint32(len(a.Type.GetText()))
		}
		if d.faults[faultHidesWhatWasDone] {
			applied.TextBytes = 0
		}
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Keyboard{Keyboard: applied}}, ""
	case d.kind == computerapi.CapabilityElements && m.GetElements().GetAction().GetAction() != nil:
		if !slices.ContainsFunc(v.trees, func(t sentTree) bool { return t.sequence == m.GetElements().GetTree() }) || m.GetElements().GetAction().GetNode() < 1 || m.GetElements().GetAction().GetNode() > 2 {
			return nil, "no such tree or node"
		}
		if set := m.GetElements().GetAction().GetSetValue(); set != nil {
			v.value = set.GetValue()
			d.screen.change()
		}
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Elements{Elements: &elementsv1alpha1.Applied{}}}, ""
	}
	return nil, "the device does not take the action"
}

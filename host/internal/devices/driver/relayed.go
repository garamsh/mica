package driver

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// MaxRelayed is the most bytes of a message between mica-node and the process: one of a driver, the
// names of the actions a Link adds to it, and what it is relayed in.
const MaxRelayed = wire.MaxDriver + 64<<10

// maxInside is more messages than there are in one of a driver besides what its device may have many of.
const maxInside = 16

// Relayed checks what the process that runs a Link passed on from it. The guest may have broken into
// that process, so mica-node holds what comes out of it to what a Link lets through. It has no lock.
type Relayed struct{ check checker }

// NewRelayed answers the check of one device from its attachment on. Memory is a monitor's; its At is
// not used.
func NewRelayed(kind string, memory *Memory) *Relayed {
	r := &Relayed{check: newChecker(kind, memory)}
	r.check.relayed = true
	return r
}

// Ready decodes and checks what the device offers.
func (r *Relayed) Ready(raw []byte) (*driverv1alpha1.Ready, error) {
	ready := &driverv1alpha1.Ready{}
	if err := decode(raw, ready, maxOffered+maxInside); err != nil {
		return nil, err
	}
	_, err := r.check.ready(ready)
	return ready, err
}

// Perform, Watch and SendWhole note what the process was asked. SendWhole answers its number.
func (r *Relayed) Perform(p *driverv1alpha1.Perform) error { return r.check.perform(p) }

func (r *Relayed) Watch(w *driverv1alpha1.Watch) error { return r.check.watch(w) }

func (r *Relayed) SendWhole() uint64 {
	r.check.asked++
	return r.check.asked
}

// Sound notes samples the process was given for a Speak.
func (r *Relayed) Sound(id uint64, s *microphonev1alpha1.Sound) { r.check.sound(id, s) }

// Progress, End and Event decode and check a message.
func (r *Relayed) Progress(raw []byte) (*driverv1alpha1.ActionProgress, error) {
	p := &driverv1alpha1.ActionProgress{}
	if err := decode(raw, p, maxInside); err != nil {
		return nil, err
	}
	_, err := r.check.message(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionProgress{ActionProgress: p}})
	return p, err
}

// End answers the end of an action, whose outcome is OUTCOME_UNSPECIFIED when it is uncertain.
func (r *Relayed) End(raw []byte) (*driverv1alpha1.ActionEnd, error) {
	e := &driverv1alpha1.ActionEnd{}
	if err := decode(raw, e, maxInside); err != nil {
		return nil, err
	}
	_, err := r.check.message(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionEnd{ActionEnd: e}})
	if err == nil {
		delete(r.check.running, e.GetId())
	}
	return e, err
}

// Event answers what the device observed, and nil for what nobody watches any more.
func (r *Relayed) Event(raw []byte) (*driverv1alpha1.DriverEvent, error) {
	e := &driverv1alpha1.DriverEvent{}
	// A node may have its bounds.
	if err := decode(raw, e, 2*int(r.check.nodes)+maxDamage+maxInside); err != nil {
		return nil, err
	}
	tell, err := r.check.message(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: e}})
	// Which slots of the guest's memory are free is the process's to know.
	clear(r.check.slots)
	if err != nil || !tell {
		return nil, err
	}
	return e, nil
}

// Left answers the actions that have no end, the oldest first, and forgets them.
func (r *Relayed) Left() []uint64 { return r.check.left() }

// decode leaves out what the host does not know, as a Link does. It refuses one with more than most
// messages inside before it decodes any, since an empty one takes far more memory than bytes.
func decode(raw []byte, m proto.Message, most int) error {
	if err := few(raw, m, most); err != nil {
		return err
	}
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, m); err != nil {
		return fmt.Errorf("%w: %w", ErrProtocol, err)
	}
	return nil
}

// FewInside refuses an encoded message like m, one that carries a driver's as bytes, with more messages
// inside than there are in any.
func FewInside(raw []byte, m proto.Message) error { return few(raw, m, maxInside) }

func few(raw []byte, m proto.Message, most int) error {
	if of := m.ProtoReflect().Descriptor(); inside(raw, of, most) > most {
		return broken("a %s has more than %d messages inside", of.Name(), most)
	}
	return nil
}

// inside counts the messages in an encoded one at any depth, and stops above most. What is no message is
// the decoder's to refuse.
func inside(raw []byte, of protoreflect.MessageDescriptor, most int) (n int) {
	for len(raw) > 0 && n <= most {
		number, kind, size := protowire.ConsumeTag(raw)
		if size < 0 {
			return n
		}
		raw = raw[size:]
		if size = protowire.ConsumeFieldValue(number, kind, raw); size < 0 {
			return n
		}
		if f := of.Fields().ByNumber(number); f != nil && f.Message() != nil && kind == protowire.BytesType {
			value, _ := protowire.ConsumeBytes(raw)
			n += 1 + inside(value, f.Message(), most-n-1)
		}
		raw = raw[size:]
	}
	return n
}

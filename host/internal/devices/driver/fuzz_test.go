package driver

import (
	"encoding/binary"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1beta1 "github.com/garamsh/mica/lib/computerapi/driver/v1beta1"
	elementsv1beta1 "github.com/garamsh/mica/lib/computerapi/elements/v1beta1"
	keyboardv1beta1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1beta1"
	monitorv1beta1 "github.com/garamsh/mica/lib/computerapi/monitor/v1beta1"
)

// slots reads as a memory of two slots, and fails the test for a read outside them.
type slots struct {
	t    *testing.T
	size int64
}

func (s slots) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > s.size {
		s.t.Fatalf("a read of %d bytes at %d of a memory of %d", len(p), off, s.size)
	}
	return len(p), nil
}

// FuzzChecker has a driver say anything: messages one after another, each its length in two bytes and
// the message. What the checker lets through is then used as the host uses it.
func FuzzChecker(f *testing.F) {
	add := func(kind uint8, ms ...*driverv1beta1.DriverMessage) {
		var data []byte
		for _, m := range ms {
			raw, err := proto.Marshal(m)
			if err != nil {
				f.Fatal(err)
			}
			data = append(binary.BigEndian.AppendUint16(data, uint16(len(raw))), raw...)
		}
		f.Add(kind, data)
	}
	frame := func(n uint64, slot uint32) *driverv1beta1.DriverMessage {
		return &driverv1beta1.DriverMessage{Message: &driverv1beta1.DriverMessage_Event{Event: &driverv1beta1.DriverEvent{Sequence: n, After: []uint64{1}, Event: &driverv1beta1.DriverEvent_Frame{Frame: &monitorv1beta1.Frame{
			Size: &monitorv1beta1.Size{Width: 16, Height: 16}, Format: monitorv1beta1.Format_FORMAT_XRGB8888, Stride: 64, Whole: true, Damage: []*monitorv1beta1.Rect{{Width: 1, Height: 1}},
			Pixels: &monitorv1beta1.Frame_Slot{Slot: &monitorv1beta1.Slot{Pool: 9, Slot: slot, Length: 1024}},
		}}}}}
	}
	end := &driverv1beta1.DriverMessage{Message: &driverv1beta1.DriverMessage_ActionEnd{ActionEnd: &driverv1beta1.ActionEnd{Id: 2, Outcome: driverv1beta1.Outcome_OUTCOME_DONE}}}
	add(0, frame(1, 0), frame(2, 1), end)
	add(1, end)
	add(1, &driverv1beta1.DriverMessage{Message: &driverv1beta1.DriverMessage_Ready{Ready: &driverv1beta1.Ready{
		Description: &driverv1beta1.Ready_Keyboard{Keyboard: &keyboardv1beta1.Description{}}, MaxSilence: durationpb.New(1),
	}}})
	add(5, &driverv1beta1.DriverMessage{Message: &driverv1beta1.DriverMessage_Event{Event: &driverv1beta1.DriverEvent{Sequence: 1, Event: &driverv1beta1.DriverEvent_Tree{Tree: &elementsv1beta1.Tree{Nodes: []*elementsv1beta1.Node{{Id: 1}}}}}}})
	kinds := []string{computerapi.CapabilityMonitor, computerapi.CapabilityKeyboard, computerapi.CapabilityPointer, computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone, computerapi.CapabilityElements}
	f.Fuzz(func(t *testing.T, kind uint8, data []byte) {
		const slotBytes = 4096
		memory := &Memory{Pool: 9, Slots: 2, SlotBytes: slotBytes, At: slots{t, 2 * slotBytes}}
		c := newChecker(kinds[int(kind)%len(kinds)], memory)
		c.watching, c.asked, c.last, c.nodes, c.largest = true, 1, 3, 2, &monitorv1beta1.Size{Width: 64, Height: 16}
		for id := range uint64(3) {
			c.running[id+1] = &running{channels: 1}
			c.done = append(c.done, id+1)
		}
		ends, dst := map[uint64]bool{}, make([]byte, slotBytes)
		for len(data) >= 2 {
			n := min(int(binary.BigEndian.Uint16(data)), len(data)-2)
			raw := data[2 : 2+n]
			data = data[2+n:]
			m := &driverv1beta1.DriverMessage{}
			if proto.Unmarshal(raw, m) != nil {
				return
			}
			if r := m.GetReady(); r != nil {
				// As a Link does, which panics for an interval that is not above 0.
				if silence, err := c.ready(r); err == nil && silence > 0 {
					time.NewTicker(aliveEvery(silence)).Stop()
					if aliveEvery(silence) < 100*time.Millisecond {
						t.Fatalf("a KeepAlive every %v", aliveEvery(silence))
					}
				}
			}
			tell, err := c.message(m)
			if err != nil {
				return
			}
			if !tell {
				continue
			}
			if e := m.GetActionEnd(); e != nil {
				if ends[e.GetId()] || e.GetId() == 0 || e.GetId() > 3 {
					t.Fatalf("action %d ended", e.GetId())
				}
				ends[e.GetId()] = true
				delete(c.running, e.GetId()) // As a Link does once the Listener was told.
			}
			if n := len(m.GetEvent().GetTree().GetNodes()); uint64(n) > uint64(c.nodes) {
				t.Fatalf("a tree of %d nodes", n)
			}
			if fr := m.GetEvent().GetFrame(); fr != nil {
				if PictureBytes(fr.GetSize()) > slotBytes {
					t.Fatalf("a picture of %d bytes", PictureBytes(fr.GetSize()))
				}
				if err := memory.Copy(dst, fr, 0, int(fr.GetSize().GetHeight())); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

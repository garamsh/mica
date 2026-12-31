package driver_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/driverfake"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	keyboard = computerapi.CapabilityKeyboard
	monitor  = computerapi.CapabilityMonitor
	pointer  = computerapi.CapabilityPointer
	speaker  = computerapi.CapabilitySpeaker
	// slow is more than a busy host takes.
	slow = 20 * time.Second
)

// told keeps what a Listener was told, in order.
type told struct {
	ch chan proto.Message
	// before holds what came with the events that name as many actions as one may.
	before chan uint64
}

func newTold() *told { return &told{ch: make(chan proto.Message, 4096), before: make(chan uint64, 16)} }

func (l *told) Progressed(id uint64, a *driverv1alpha1.Applied) {
	l.ch <- &driverv1alpha1.ActionProgress{Id: id, Applied: a}
}
func (l *told) Ended(e *driverv1alpha1.ActionEnd) { l.ch <- e }
func (l *told) WentNeutral()                      { l.ch <- &driverv1alpha1.WentNeutral{} }
func (l *told) Observed(e *driverv1alpha1.DriverEvent, before uint64) {
	if before != 0 {
		l.before <- before
	}
	l.ch <- e
}

// next waits for the next thing told that is a T.
func next[T proto.Message](t *testing.T, l *told) T {
	t.Helper()
	for late := time.After(slow); ; {
		select {
		case m := <-l.ch:
			if is, ok := m.(T); ok {
				return is
			}
		case <-late:
			require.Fail(t, "the Listener was told nothing", "%T", *new(T))
		}
	}
}

// connections answers both ends of n connections.
func connections(t *testing.T, n int) (ours, theirs []net.Conn) {
	t.Helper()
	lis, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	defer lis.Close()
	for range n {
		a, err := net.Dial("unix", lis.Addr().String())
		require.NoError(t, err)
		b, err := lis.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		ours, theirs = append(ours, a), append(theirs, b)
	}
	return ours, theirs
}

func memory(t *testing.T) *driver.Memory {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory")
	f, err := os.Create(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	m := &driver.Memory{Pool: 7, Path: path, Slots: 3, SlotBytes: 1 << 20, At: f}
	require.NoError(t, f.Truncate(int64(m.Slots)*int64(m.SlotBytes)))
	return m
}

func action(kind string) *driverv1alpha1.Perform {
	switch kind {
	case monitor:
		return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Monitor{Monitor: &monitorv1alpha1.Action{Action: &monitorv1alpha1.Action_Resize{Resize: &monitorv1alpha1.Resize{Size: &monitorv1alpha1.Size{Width: 200, Height: 100}}}}}}
	case computerapi.CapabilityPointer:
		return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Pointer{Pointer: &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: 0x110}}}}}
	case keyboard:
		return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Keyboard{Keyboard: &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: 30}}}}}}
	case computerapi.CapabilityMicrophone:
		return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Microphone{Microphone: &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: 48000, Channels: 1}}}}}}
	case computerapi.CapabilityElements:
		return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: 1, Action: &elementsv1alpha1.Action{}}}}
	}
	return nil
}

func numbered(id uint64, p *driverv1alpha1.Perform) *driverv1alpha1.Perform {
	p.Id = id
	return p
}

func TestLink_WithADriverOfEachDevice(t *testing.T) {
	for _, kind := range driverfake.Kinds {
		t.Run(filepath.Dir(kind), func(t *testing.T) {
			fake := driverfake.New(driverfake.Options{Kind: kind})
			t.Cleanup(fake.Close)
			ours, theirs := connections(t, 2)
			for _, c := range theirs {
				go fake.Handle(c)
			}
			l, cfg := newTold(), driver.Config{Kind: kind, Settings: "{}"}
			cfg.Listener = l
			if kind == monitor {
				cfg.Memory = memory(t)
			}
			link, err := driver.Open(t.Context(), ours[0], ours[1], cfg)
			require.NoError(t, err)
			require.NotNil(t, link.Ready())

			p := action(kind)
			if p != nil {
				link.Hold(true)
				require.NoError(t, link.Perform(numbered(5, p), time.Minute))
				if kind == computerapi.CapabilityMicrophone {
					require.NoError(t, link.Sound(5, &microphonev1alpha1.Sound{Samples: make([]byte, 9600), Last: true}))
				}
				assert.Equal(t, uint64(5), next[*driverv1alpha1.ActionEnd](t, l).GetId())
			}
			for range 2 {
				require.NoError(t, link.Stop())
			}
			if p != nil {
				require.NoError(t, link.Perform(numbered(6, action(kind)), time.Minute))
				if kind == computerapi.CapabilityMicrophone {
					link.Cancel(6)
				}
				e := next[*driverv1alpha1.ActionEnd](t, l)
				assert.Equal(t, uint64(6), e.GetId())
				assert.NotEqual(t, driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH, e.GetOutcome(), "it has the epoch of the stop")
			}

			var w *driverv1alpha1.Watch
			switch kind {
			case monitor:
				w = &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888}}}}
			case computerapi.CapabilitySpeaker:
				w = &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{Format: link.Ready().GetSpeaker().GetFormats()[0]}}}
			case computerapi.CapabilityElements:
				w = &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}}}
			}
			if w != nil {
				require.NoError(t, link.Watch(w))
				require.NotNil(t, next[*driverv1alpha1.DriverEvent](t, l).GetEvent())
				if kind != computerapi.CapabilitySpeaker {
					require.NoError(t, link.SendWhole())
					for e := next[*driverv1alpha1.DriverEvent](t, l); e.GetAnswers() != 1; e = next[*driverv1alpha1.DriverEvent](t, l) {
						link.Release(e.GetFrame().GetSlot().GetSlot())
					}
				}
			}
			link.Close()
			require.ErrorIs(t, link.Err(), net.ErrClosed)
			require.ErrorIs(t, link.Stop(), driver.ErrEnded)
		})
	}
}

// guest is a driver the test speaks for, message by message.
type guest struct {
	t             *testing.T
	actions, stop *wire.Conn
	raw           net.Conn
	heard         chan *driverv1alpha1.HostMessage
	events        uint64
}

func ready(kind string) *driverv1alpha1.Ready {
	r := &driverv1alpha1.Ready{MaxSilence: durationpb.New(time.Second)}
	switch kind {
	case keyboard:
		r.Description = &driverv1alpha1.Ready_Keyboard{Keyboard: &keyboardv1alpha1.Description{}}
	case monitor:
		r.Description = &driverv1alpha1.Ready_Monitor{Monitor: &monitorv1alpha1.Description{Size: &monitorv1alpha1.Size{Width: 64, Height: 32}}}
	case pointer:
		r.Description = &driverv1alpha1.Ready_Pointer{Pointer: &pointerv1alpha1.Description{}}
	case computerapi.CapabilitySpeaker:
		r.Description = &driverv1alpha1.Ready_Speaker{Speaker: &speakerv1alpha1.Description{}}
	case computerapi.CapabilityMicrophone:
		r.Description = &driverv1alpha1.Ready_Microphone{Microphone: &microphonev1alpha1.Description{}}
	case computerapi.CapabilityElements:
		r.Description = &driverv1alpha1.Ready_Elements{Elements: &elementsv1alpha1.Description{MaxNodes: 2}}
	}
	return r
}

func says(m any) *driverv1alpha1.DriverMessage {
	switch m := m.(type) {
	case *driverv1alpha1.Ready:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Ready{Ready: m}}
	case *driverv1alpha1.Fault:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Fault{Fault: m}}
	case *driverv1alpha1.DriverEvent:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: m}}
	case *driverv1alpha1.ActionEnd:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionEnd{ActionEnd: m}}
	case *driverv1alpha1.ActionProgress:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_ActionProgress{ActionProgress: m}}
	case *driverv1alpha1.WentNeutral:
		return &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_WentNeutral{WentNeutral: m}}
	}
	return &driverv1alpha1.DriverMessage{}
}

// opened answers a link whose driver is the test.
func opened(t *testing.T, kind string) (*driver.Link, *told, *guest) {
	t.Helper()
	l := newTold()
	cfg := driver.Config{Kind: kind, Settings: "{}", Listener: l}
	if kind == monitor {
		cfg.Memory = memory(t)
	}
	link, g, err := open(t, cfg, says(ready(kind)))
	require.NoError(t, err)
	t.Cleanup(link.Close)
	return link, l, g
}

func open(t *testing.T, cfg driver.Config, first *driverv1alpha1.DriverMessage) (*driver.Link, *guest, error) {
	t.Helper()
	ours, theirs := connections(t, 2)
	g := &guest{t: t, actions: wire.NewConn(theirs[0], wire.MaxDriver), stop: wire.NewConn(theirs[1], wire.MaxDriver), raw: theirs[0], heard: make(chan *driverv1alpha1.HostMessage, 4096)}
	if first != nil {
		g.say(first)
	}
	ctx, cancel := context.WithTimeout(t.Context(), slow)
	defer cancel()
	link, err := driver.Open(ctx, ours[0], ours[1], cfg)
	var pre [2]driverv1alpha1.Preamble
	for i, c := range []*wire.Conn{g.actions, g.stop} {
		_, rerr := c.Receive(&pre[i])
		require.NoError(t, rerr)
		assert.Equal(t, cfg.Kind, pre[i].GetKind())
	}
	assert.Equal(t, driverv1alpha1.Channel_CHANNEL_ACTIONS, pre[0].GetChannel())
	assert.Equal(t, driverv1alpha1.Channel_CHANNEL_STOP, pre[1].GetChannel())
	assert.Equal(t, pre[0].GetPair(), pre[1].GetPair())
	assert.NotZero(t, pre[0].GetPair())
	return link, g, err
}

func (g *guest) listen() {
	go func() {
		defer close(g.heard)
		for {
			m := &driverv1alpha1.HostMessage{}
			if _, err := g.actions.Receive(m); err != nil {
				return
			}
			g.heard <- m
		}
	}()
}

// asked waits for the host's next stop, and answers its epoch.
func (g *guest) asked() uint64 {
	m := &driverv1alpha1.StopRequest{}
	_, err := g.stop.Receive(m)
	assert.NoError(g.t, err)
	return m.GetEpoch()
}

// stops has the driver answer the next stop as it should.
func (g *guest) stops() {
	go func() { _ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: g.asked()}) }()
}

func (g *guest) say(m *driverv1alpha1.DriverMessage) {
	g.t.Helper()
	require.NoError(g.t, g.actions.Send(m))
}

func ended(t *testing.T, link *driver.Link) error {
	t.Helper()
	select {
	case <-link.Done():
		return link.Err()
	case <-time.After(slow):
		require.Fail(t, "the link did not end")
		return nil
	}
}

func frame(change func(*monitorv1alpha1.Frame)) *driverv1alpha1.DriverEvent {
	f := &monitorv1alpha1.Frame{
		Size: &monitorv1alpha1.Size{Width: 64, Height: 32}, Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: 300, Whole: true,
		Damage: []*monitorv1alpha1.Rect{{X: 60, Y: 30, Width: 4, Height: 2}},
		Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: 7, Slot: 2, Length: 300 * 32}},
	}
	if change != nil {
		change(f)
	}
	return &driverv1alpha1.DriverEvent{Sequence: 1, HappenedNs: 1, Event: &driverv1alpha1.DriverEvent_Frame{Frame: f}}
}

// Each of these is one message a guest that took its driver over sends in place of a good one, which
// the first case of each device is.
func TestLink_EndsWithADriverThatBreaksTheContract(t *testing.T) {
	const good = ""
	end := func(e *driverv1alpha1.ActionEnd) *driverv1alpha1.DriverMessage { return says(e) }
	of := func(change func(*monitorv1alpha1.Frame)) *driverv1alpha1.DriverMessage { return says(frame(change)) }
	slot := func(change func(*monitorv1alpha1.Slot)) *driverv1alpha1.DriverMessage {
		return of(func(f *monitorv1alpha1.Frame) { change(f.GetSlot()) })
	}
	resized := func(w, h uint32) *driverv1alpha1.Applied {
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: &monitorv1alpha1.Size{Width: w, Height: h}}}}
	}
	moved := func(x, y uint32) *driverv1alpha1.Applied {
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Pointer{Pointer: &pointerv1alpha1.Applied{Position: &pointerv1alpha1.Position{X: x, Y: y}}}}
	}
	sound := func(position uint64, bytes int) *driverv1alpha1.DriverMessage {
		return says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Sound{Sound: &speakerv1alpha1.Sound{Position: position, Samples: make([]byte, bytes)}}})
	}
	size := func(w, h, stride uint32, length uint64) *driverv1alpha1.DriverMessage {
		return of(func(f *monitorv1alpha1.Frame) {
			f.Size, f.Stride, f.GetSlot().Length, f.Damage = &monitorv1alpha1.Size{Width: w, Height: h}, stride, length, nil
		})
	}
	for _, c := range []struct {
		name, kind, why string
		m               *driverv1alpha1.DriverMessage
	}{
		{"an end", keyboard, good, end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE})},
		{"an end of no action", keyboard, "action 4", end(&driverv1alpha1.ActionEnd{Id: 4, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE})},
		{"an end without an outcome", keyboard, "no outcome", end(&driverv1alpha1.ActionEnd{Id: 3})},
		{"what another device does", keyboard, "did what one of", end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE, Applied: &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{}}}})},
		{"a size", monitor, good, end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE, Applied: resized(64, 32)})},
		{"a size above the largest", monitor, "a size of 65x32", end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE, Applied: resized(65, 32)})},
		{"a size of nothing", monitor, "a size of 64x0", says(&driverv1alpha1.ActionProgress{Id: 3, Applied: resized(64, 0)})},
		{"a pointer's action", pointer, good, end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE, Applied: moved(16383, 16383)})},
		{"a pointer that is nowhere", pointer, "at 16384, 0", end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE, Applied: moved(16384, 0)})},
		{"a pointer's state", pointer, good, says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Pointer{Pointer: &pointerv1alpha1.State{Position: &pointerv1alpha1.Position{X: 1}, Held: []uint32{0x110, 0x2ff}}}})},
		{"a state nowhere", pointer, "at 0, 16384", says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Pointer{Pointer: &pointerv1alpha1.State{Position: &pointerv1alpha1.Position{Y: 16384}}}})},
		{"a button that is none", pointer, "the code 768", says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Pointer{Pointer: &pointerv1alpha1.State{Held: []uint32{0x300}}}})},
		{"a key held twice", keyboard, "the code 30", says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{Held: []uint32{30, 31, 30}}}})},
		{"a sound", speaker, good, sound(1<<62, 4)},
		{"a sound past every other", speaker, "a sound of 4 bytes", sound(1<<62+1, 4)},
		{"half a sample", speaker, "a sound of 3 bytes", sound(0, 3)},
		{"progress of no action", keyboard, "action 9", says(&driverv1alpha1.ActionProgress{Id: 9})},
		{"a second Ready", keyboard, "a second Ready", says(ready(keyboard))},
		{"a Fault later", keyboard, "a second Ready or Fault", says(&driverv1alpha1.Fault{})},
		{"a frame of a keyboard", keyboard, "observed what", of(nil)},
		{"a frame", monitor, good, of(nil)},
		{"a missing event", monitor, "event 2 came after 0", says(&driverv1alpha1.DriverEvent{Sequence: 2})},
		{"4096 actions done before", monitor, good, says(&driverv1alpha1.DriverEvent{Sequence: 1, After: make([]uint64, 4096), Event: frame(nil).GetEvent()})},
		{"more actions done before", monitor, "names 4097 actions", says(&driverv1alpha1.DriverEvent{Sequence: 1, After: make([]uint64, 4097), Event: frame(nil).GetEvent()})},
		{"neutral in a later epoch", keyboard, "neutral in epoch 2", says(&driverv1alpha1.WentNeutral{Epoch: 2})},
		{"an answer to nothing", monitor, "nobody asked", says(&driverv1alpha1.DriverEvent{Sequence: 1, Answers: 1, Event: frame(nil).GetEvent()})},
		{"another pool", monitor, "in pool 8", slot(func(s *monitorv1alpha1.Slot) { s.Pool = 8 })},
		{"a slot past the last", monitor, "in slot 3 of 3", slot(func(s *monitorv1alpha1.Slot) { s.Slot = 3 })},
		{"a slot far past it", monitor, "in slot 4294967295", slot(func(s *monitorv1alpha1.Slot) { s.Slot = 1<<32 - 1 })},
		{"bytes past the slot", monitor, "has 1048577 bytes", slot(func(s *monitorv1alpha1.Slot) { s.Length = 1<<20 + 1 })},
		{"fewer bytes than its rows", monitor, "needs 9556", slot(func(s *monitorv1alpha1.Slot) { s.Length = 9555 })},
		{"pixels in the message", monitor, "not XRGB8888", of(func(f *monitorv1alpha1.Frame) { f.Pixels = &monitorv1alpha1.Frame_Data{Data: []byte("x")} })},
		{"video", monitor, "not XRGB8888", of(func(f *monitorv1alpha1.Frame) { f.Format = monitorv1alpha1.Format_FORMAT_H264 })},
		{"no size", monitor, "0x0", of(func(f *monitorv1alpha1.Frame) { f.Size = nil })},
		{"no width", monitor, "0x1", size(0, 1, 0, 1<<20)},
		{"no height", monitor, "64x0", size(64, 0, 256, 1<<20)},
		{"rows shorter than the picture", monitor, "does not fit", size(64, 32, 255, 1<<20)},
		{"a picture past the slot", monitor, "does not fit", size(1024, 257, 4096, 1<<20)},
		{"a size whose bytes overflow", monitor, "does not fit", size(1<<30, 1, 0, 1<<20)},
		{"rows whose bytes overflow", monitor, "does not fit", size(1, 1<<31, 1<<31, 1<<20)},
		{"a picture wider than the largest", monitor, "above the monitor's largest", size(65, 32, 260, 1<<20)},
		{"a picture higher than the largest", monitor, "above the monitor's largest", size(64, 33, 256, 1<<20)},
		{"a change outside the picture", monitor, "outside itself", of(func(f *monitorv1alpha1.Frame) { f.Damage[0].Width = 5 })},
		{"a change that overflows into it", monitor, "outside itself", of(func(f *monitorv1alpha1.Frame) { f.Damage[0].X, f.Damage[0].Width = 1<<32-1, 2 })},
	} {
		t.Run(c.name, func(t *testing.T) {
			link, l, g := opened(t, c.kind)
			if p := action(c.kind); p != nil {
				require.NoError(t, link.Perform(numbered(3, p), time.Minute))
			}
			switch c.kind {
			case monitor:
				require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
			case speaker:
				require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{}}))
			}
			g.say(c.m)
			if c.why == good {
				assert.NotNil(t, next[proto.Message](t, l))
				return
			}
			err := ended(t, link)
			require.ErrorIs(t, err, driver.ErrProtocol)
			require.ErrorContains(t, err, c.why)
			if c.kind != speaker {
				e := next[*driverv1alpha1.ActionEnd](t, l)
				assert.Equal(t, uint64(3), e.GetId())
				assert.Zero(t, e.GetOutcome(), "what was done of it is uncertain")
			}
			assert.Empty(t, l.ch, "the Listener is told nothing of it")
			assert.ErrorIs(t, link.Perform(numbered(9, action(keyboard)), time.Minute), driver.ErrEnded)
		})
	}

	t.Run("no message", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		require.NoError(t, g.actions.SendBytes([]byte{0xff, 0xff}))
		require.ErrorIs(t, ended(t, link), driver.ErrProtocol)
	})
	t.Run("a length above the most", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		_, err := g.raw.Write([]byte{0xff, 0xff, 0xff, 0xff})
		require.NoError(t, err)
		require.ErrorIs(t, ended(t, link), driver.ErrProtocol)
	})
	t.Run("an action that ends twice", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		require.NoError(t, link.Perform(numbered(3, action(keyboard)), time.Minute))
		for range 2 {
			g.say(end(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
		}
		require.ErrorContains(t, ended(t, link), "does not run")
	})
	t.Run("a slot the host has", func(t *testing.T) {
		link, _, g := opened(t, monitor)
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
		g.say(of(nil))
		second := frame(nil)
		second.Sequence = 2
		g.say(says(second))
		require.ErrorContains(t, ended(t, link), "slot 2, which the host did not give back")
	})
	t.Run("a speaker that went neutral", func(t *testing.T) {
		link, _, g := opened(t, computerapi.CapabilitySpeaker)
		g.say(says(&driverv1alpha1.WentNeutral{}))
		require.ErrorContains(t, ended(t, link), "takes no action")
	})
	t.Run("a part of a frame for a whole one", func(t *testing.T) {
		link, _, g := opened(t, monitor)
		require.NoError(t, link.SendWhole())
		part := frame(func(f *monitorv1alpha1.Frame) { f.Whole = false })
		part.Answers = 1 << 32
		g.say(says(part))
		require.ErrorContains(t, ended(t, link), "not whole")
	})
	t.Run("the answer to another stop", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		go func() { _ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: g.asked() - 1}) }()
		require.ErrorIs(t, link.Stop(), driver.ErrEnded)
		require.ErrorContains(t, ended(t, link), "with 1")
	})
	t.Run("a stop nobody asked for", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		require.NoError(t, g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 2}))
		require.ErrorContains(t, ended(t, link), "a stop nobody asked for")
	})
	t.Run("a second answer to a stop", func(t *testing.T) {
		link, _, g := opened(t, keyboard)
		g.stops()
		require.NoError(t, link.Stop())
		require.NoError(t, g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 2}))
		require.ErrorContains(t, ended(t, link), "a stop nobody asked for")
	})
	t.Run("a tree of more nodes than it said", func(t *testing.T) {
		link, l, g := opened(t, computerapi.CapabilityElements)
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
		tree := func(sequence uint64, nodes int) *driverv1alpha1.DriverMessage {
			tr := &elementsv1alpha1.Tree{}
			for id := range nodes {
				tr.Nodes = append(tr.Nodes, &elementsv1alpha1.Node{Id: uint32(id + 1)})
			}
			return says(&driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Tree{Tree: tr}})
		}
		g.say(tree(1, 2))
		require.Len(t, next[*driverv1alpha1.DriverEvent](t, l).GetTree().GetNodes(), 2)
		g.say(tree(2, 3))
		require.ErrorContains(t, ended(t, link), "has 3 nodes")
	})
	for name, c := range map[string]struct {
		tree *elementsv1alpha1.Tree
		why  string
	}{
		"a node named 0":           {&elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{}}}, "the id 0"},
		"two nodes of one id":      {&elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1}, {Id: 1}}}, "the id 1"},
		"a node in itself":         {&elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Parent: 1}}}, "the parent of node 1"},
		"a parent that is late":    {&elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Parent: 2}, {Id: 2}}}, "the parent of node 1"},
		"a node beyond any screen": {&elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Bounds: &monitorv1alpha1.Rect{X: 1 << 31}}}}, "node 1 is at"},
		"a reading of long ago":    {&elementsv1alpha1.Tree{ReadNs: uint64(time.Hour)}, "the reading of a tree"},
	} {
		t.Run(name, func(t *testing.T) {
			link, _, g := opened(t, computerapi.CapabilityElements)
			require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
			g.say(says(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Tree{Tree: c.tree}}))
			require.ErrorContains(t, ended(t, link), c.why)
		})
	}
}

func TestLink_CutsWhatIsOnlyLong(t *testing.T) {
	link, l, g := opened(t, keyboard)
	require.NoError(t, link.Perform(numbered(1, action(keyboard)), time.Minute))
	g.say(says(nil)) // A message the host does not know yet.
	g.say(says(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_FAILED, Detail: "x" + strings.Repeat("é", 1000)}))
	assert.Equal(t, "x"+strings.Repeat("é", 511), next[*driverv1alpha1.ActionEnd](t, l).GetDetail())

	screen, shown, m := opened(t, monitor)
	require.NoError(t, screen.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
	m.say(says(frame(func(f *monitorv1alpha1.Frame) {
		for range 256 {
			f.Damage = append(f.Damage, f.Damage[0])
		}
	})))
	assert.Empty(t, next[*driverv1alpha1.DriverEvent](t, shown).GetFrame().GetDamage(), "all of it may have changed")
}

func TestLink_AnOutcomeTheHostDoesNotKnowIsUncertain(t *testing.T) {
	link, l, g := opened(t, keyboard)
	for i, o := range []driverv1alpha1.Outcome{6, -1, driverv1alpha1.Outcome_OUTCOME_DONE} {
		id := uint64(i + 1)
		require.NoError(t, link.Perform(numbered(id, action(keyboard)), time.Minute))
		g.say(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: o}))
		e := next[*driverv1alpha1.ActionEnd](t, l)
		require.Equal(t, id, e.GetId())
		if o == driverv1alpha1.Outcome_OUTCOME_DONE {
			require.Equal(t, o, e.GetOutcome(), "the connection goes on")
		} else {
			require.Zero(t, e.GetOutcome())
		}
	}
}

// These are defects of the host's own, and the driver hears of none.
func TestLink_RefusesWhatTheHostMayNotAsk(t *testing.T) {
	link, _, g := opened(t, keyboard)
	g.listen()
	require.NoError(t, link.Perform(numbered(5, action(keyboard)), time.Minute))
	require.ErrorContains(t, link.Perform(numbered(5, action(keyboard)), time.Minute), "comes after")
	require.ErrorContains(t, link.Perform(numbered(6, action(monitor)), time.Minute), "is given to")
	require.ErrorContains(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}), "is given to")
	require.NoError(t, link.Sound(9, &microphonev1alpha1.Sound{}), "of no action")
	link.Release(1)
	link.Cancel(9)
	link.Cancel(5)
	require.NotNil(t, (<-g.heard).GetOpen())
	require.NotNil(t, (<-g.heard).GetPerform())
	require.Equal(t, uint64(5), (<-g.heard).GetCancel().GetId())
}

func TestOpen_RefusesADriverThatIsNotReady(t *testing.T) {
	with := func(kind string, change func(*driverv1alpha1.Ready)) *driverv1alpha1.DriverMessage {
		r := ready(kind)
		change(r)
		return says(r)
	}
	for _, c := range []struct {
		name, kind string
		first      *driverv1alpha1.DriverMessage
		is         error
		why        string
	}{
		{"a fault", keyboard, says(&driverv1alpha1.Fault{Detail: "no \x1b[2J keys"}), driver.ErrFault, `no \x1b[2J keys`},
		{"an event first", keyboard, says(&driverv1alpha1.DriverEvent{Sequence: 1}), driver.ErrProtocol, "first message"},
		{"another device", keyboard, says(ready(monitor)), driver.ErrProtocol, "another device"},
		{"no silence", keyboard, with(keyboard, func(r *driverv1alpha1.Ready) { r.MaxSilence = nil }), driver.ErrProtocol, "max_silence"},
		{"a silence of 1 ns", keyboard, with(keyboard, func(r *driverv1alpha1.Ready) { r.MaxSilence = durationpb.New(1) }), driver.ErrProtocol, "max_silence"},
		{"a silence of 5 ns", keyboard, with(keyboard, func(r *driverv1alpha1.Ready) { r.MaxSilence = durationpb.New(5) }), driver.ErrProtocol, "max_silence"},
		{"a silence just too short", keyboard, with(keyboard, func(r *driverv1alpha1.Ready) { r.MaxSilence = durationpb.New(500*time.Millisecond - 1) }), driver.ErrProtocol, "max_silence"},
		{"a long silence", keyboard, with(keyboard, func(r *driverv1alpha1.Ready) { r.MaxSilence = durationpb.New(5*time.Second + 1) }), driver.ErrProtocol, "max_silence"},
		{"no size", monitor, with(monitor, func(r *driverv1alpha1.Ready) { r.GetMonitor().Size = nil }), driver.ErrProtocol, "no size"},
		{"a size past the slot", monitor, with(monitor, func(r *driverv1alpha1.Ready) {
			r.GetMonitor().MaxSize = &monitorv1alpha1.Size{Width: 1024, Height: 257}
		}), driver.ErrProtocol, "does not fit"},
		{"a size too wide", monitor, with(monitor, func(r *driverv1alpha1.Ready) {
			r.GetMonitor().MaxSize = &monitorv1alpha1.Size{Width: 16385, Height: 1}
		}), driver.ErrProtocol, "16385x1"},
		{"many formats of a speaker", computerapi.CapabilitySpeaker, with(computerapi.CapabilitySpeaker, func(r *driverv1alpha1.Ready) {
			r.GetSpeaker().Formats = slices.Repeat([]*speakerv1alpha1.Format{{}}, 65)
		}), driver.ErrProtocol, "65 formats, above 64"},
		{"many formats of a microphone", computerapi.CapabilityMicrophone, with(computerapi.CapabilityMicrophone, func(r *driverv1alpha1.Ready) {
			r.GetMicrophone().Formats = slices.Repeat([]*microphonev1alpha1.Format{{}}, 65)
		}), driver.ErrProtocol, "65 formats, above 64"},
		{"many formats of a monitor", monitor, with(monitor, func(r *driverv1alpha1.Ready) {
			r.GetMonitor().Formats = make([]monitorv1alpha1.Format, 65)
		}), driver.ErrProtocol, "65 formats, above 64"},
		{"many buttons", pointer, with(pointer, func(r *driverv1alpha1.Ready) { r.GetPointer().Buttons = make([]uint32, 65) }), driver.ErrProtocol, "65 buttons, above 64"},
		{"trees of many nodes", computerapi.CapabilityElements, with(computerapi.CapabilityElements, func(r *driverv1alpha1.Ready) { r.GetElements().MaxNodes = 16385 }), driver.ErrProtocol, "16385, above 16384"},
		{"a size too high", monitor, with(monitor, func(r *driverv1alpha1.Ready) {
			r.GetMonitor().MaxSize = &monitorv1alpha1.Size{Width: 1, Height: 16385}
		}), driver.ErrProtocol, "1x16385"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := driver.Config{Kind: c.kind, Listener: newTold()}
			if c.kind == monitor {
				cfg.Memory = memory(t)
			}
			_, g, err := open(t, cfg, c.first)
			require.ErrorIs(t, err, c.is)
			require.ErrorContains(t, err, c.why)
			require.NoError(t, g.raw.SetReadDeadline(time.Now().Add(slow)))
			_, err = io.Copy(io.Discard, g.raw)
			require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "the connection stays open")
		})
	}
}

func TestOpen_EndsWithItsContext(t *testing.T) {
	ours, _ := connections(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := driver.Open(ctx, ours[0], ours[1], driver.Config{Kind: keyboard, Listener: newTold()})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOpen_TakesTheLongestSides(t *testing.T) {
	for _, size := range []*monitorv1alpha1.Size{{Width: 16384, Height: 16}, {Width: 16, Height: 16384}} {
		r := ready(monitor)
		r.GetMonitor().MaxSize = size
		link, _, err := open(t, driver.Config{Kind: monitor, Listener: newTold(), Memory: memory(t)}, says(r))
		require.NoError(t, err)
		link.Close()
	}
}

// piped answers a link whose driver is the test over connections that keep nothing: a message is sent
// once the test has read it. It is for a bubble, where the time a test waits is not spent.
func piped(t *testing.T, kind string) (*driver.Link, *told, *guest) {
	t.Helper()
	l := newTold()
	link, g := pipedTo(t, kind, l)
	return link, l, g
}

func pipedTo(t *testing.T, kind string, l driver.Listener) (*driver.Link, *guest) {
	t.Helper()
	actions, theirActions := net.Pipe()
	stop, theirStop := net.Pipe()
	g := &guest{t: t, actions: wire.NewConn(theirActions, wire.MaxDriver), stop: wire.NewConn(theirStop, wire.MaxDriver), raw: theirActions, heard: make(chan *driverv1alpha1.HostMessage, 4096)}
	go func() {
		for _, c := range []*wire.Conn{g.actions, g.stop} {
			_, err := c.Receive(&driverv1alpha1.Preamble{})
			assert.NoError(t, err)
		}
		assert.NotNil(t, g.hears().GetOpen())
		r := ready(kind)
		r.MaxSilence = durationpb.New(500 * time.Millisecond)
		assert.NoError(t, g.actions.Send(says(r)))
	}()
	cfg := driver.Config{Kind: kind, Settings: "{}", Listener: l}
	if kind == monitor {
		cfg.Memory = memory(t)
	}
	link, err := driver.Open(t.Context(), actions, stop, cfg)
	require.NoError(t, err)
	t.Cleanup(link.Close)
	time.AfterFunc(time.Minute, link.Close) // A test that waits for what does not come fails then.
	return link, g
}

// hears reads the host's next message, or nil when the connection ended.
func (g *guest) hears() *driverv1alpha1.HostMessage {
	m := &driverv1alpha1.HostMessage{}
	if _, err := g.actions.Receive(m); err != nil {
		return nil
	}
	return m
}

func TestOpen_WaitsNoLongerThanTenSecondsByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		actions, theirActions := net.Pipe()
		stop, theirStop := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, theirActions) }()
		go func() { _, _ = io.Copy(io.Discard, theirStop) }()
		began := time.Now()
		_, err := driver.Open(t.Context(), actions, stop, driver.Config{Kind: keyboard, Listener: newTold()})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 10*time.Second, time.Since(began))
	})
}

func TestLink_OneKeepAliveWaitsAtMost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, _, g := piped(t, keyboard)
		link.Hold(true)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		began, n := time.Now(), 0
		for time.Since(began) == 0 {
			require.NotNil(t, g.hears().GetKeepAlive())
			n++
		}
		assert.LessOrEqual(t, n, 2, "one that waited, and one at the next time")
	})
}

func TestLink_EndsWhenWhatItSentWasNotReadInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, _, g := piped(t, computerapi.CapabilityMicrophone)
		require.NoError(t, link.Perform(numbered(1, action(computerapi.CapabilityMicrophone)), time.Minute))
		require.NotNil(t, g.hears().GetPerform())
		for range 60 {
			require.NoError(t, link.Sound(1, &microphonev1alpha1.Sound{Samples: make([]byte, 60<<10)}))
		}
		began, read := time.Now(), make(chan struct{})
		go func() {
			defer close(read)
			for g.hears() != nil {
				time.Sleep(time.Second)
			}
		}()
		<-link.Done()
		require.ErrorIs(t, link.Err(), os.ErrDeadlineExceeded)
		assert.Equal(t, 5*time.Second, time.Since(began), "a driver that reads a little is not waited for longer")
		<-read
	})
}

func TestStop_ReturnsOnlyAfterItsRequestWasSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, _, g := piped(t, keyboard)
		stopped := make(chan error, 1)
		go func() { stopped <- link.Stop() }()
		synctest.Wait()
		require.NoError(t, g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 2}), "it knows what the next epoch is")
		synctest.Wait()
		require.Empty(t, stopped)
		require.Equal(t, uint64(2), g.asked())
		require.NoError(t, <-stopped)
	})
}

func TestLink_AnEventWithTheMostActionsStandsForThoseBefore(t *testing.T) {
	link, l, g := opened(t, keyboard)
	g.listen()
	for id := uint64(1); id <= 4200; id++ {
		require.NoError(t, link.Perform(numbered(id, action(keyboard)), time.Minute))
		g.say(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
		next[*driverv1alpha1.ActionEnd](t, l)
	}
	e := &driverv1alpha1.DriverEvent{Event: &driverv1alpha1.DriverEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{}}}
	names := func(from, to uint64) []uint64 {
		e.Sequence, e.After = e.Sequence+1, nil
		for id := from; id <= to; id++ {
			e.After = append(e.After, id)
		}
		g.say(says(e))
		return next[*driverv1alpha1.DriverEvent](t, l).GetAfter()
	}
	require.Len(t, names(105, 4200), 4096)
	require.Len(t, l.before, 1)
	require.Equal(t, uint64(105), <-l.before)
	for id := uint64(4201); id <= 4201+4095; id++ {
		require.NoError(t, link.Perform(numbered(id, action(keyboard)), time.Minute))
		g.say(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
		next[*driverv1alpha1.ActionEnd](t, l)
	}
	require.Len(t, names(4202, 4201+4095), 4095)
	require.Empty(t, l.before, "it left none out")
}

func TestStop_IsNotLateForAnEventThatNamesAMillionActions(t *testing.T) {
	link, l, g := opened(t, keyboard)
	g.listen()
	for id := uint64(1); id <= 4096; id++ {
		require.NoError(t, link.Perform(numbered(id, action(keyboard)), time.Minute))
		g.say(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
		next[*driverv1alpha1.ActionEnd](t, l)
	}
	e := &driverv1alpha1.DriverEvent{Sequence: 1, After: make([]uint64, 1_000_000)}
	go func() {
		for range 6 {
			if g.actions.Send(says(e)) != nil {
				return
			}
			e.Sequence++
		}
	}()
	time.Sleep(20 * time.Millisecond)
	began := time.Now()
	require.ErrorIs(t, link.Stop(), driver.ErrEnded)
	assert.Less(t, time.Since(began), time.Second)
	require.ErrorContains(t, ended(t, link), "names 1000000 actions")
}

func TestStop_WaitsForTheAnswerAndForEveryEnd(t *testing.T) {
	link, l, g := opened(t, keyboard)
	require.NoError(t, link.Perform(numbered(3, action(keyboard)), time.Minute))
	stopped := make(chan error, 1)
	go func() { stopped <- link.Stop() }()
	require.Equal(t, uint64(2), g.asked())
	require.ErrorIs(t, link.Perform(numbered(4, action(keyboard)), time.Minute), driver.ErrNeutral)
	require.NoError(t, g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 2}))
	select {
	case err := <-stopped:
		require.Fail(t, "an action has not ended", "%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	g.say(says(&driverv1alpha1.ActionEnd{Id: 3, Outcome: driverv1alpha1.Outcome_OUTCOME_CANCELLED}))
	require.NoError(t, <-stopped)
	assert.Len(t, l.ch, 1, "the Listener knows of the end before")

	g.listen()
	require.NoError(t, link.Perform(numbered(5, action(keyboard)), time.Minute))
	for m := range g.heard {
		if p := m.GetPerform(); p.GetId() == 5 {
			assert.Equal(t, uint64(2), p.GetEpoch())
			return
		}
	}
	require.Fail(t, "the driver got no action")
}

func TestStop_ADriverThatDoesNotBecomeNeutralIsEnded(t *testing.T) {
	for name, does := range map[string]func(*guest){
		"says nothing":            func(*guest) {},
		"leaves an action":        func(g *guest) { _ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 2}) },
		"answers another epoch":   func(g *guest) { _ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: 1}) },
		"ends an action alone":    func(g *guest) { _ = g.actions.Send(says(&driverv1alpha1.ActionEnd{Id: 3, Outcome: 1})) },
		"ends the stop channel":   func(g *guest) { _ = g.stop.Close() },
		"ends the action channel": func(g *guest) { _ = g.actions.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			link, l, g := opened(t, keyboard)
			require.NoError(t, link.Perform(numbered(3, action(keyboard)), time.Minute))
			go func() {
				g.asked()
				does(g)
			}()
			began := time.Now()
			require.ErrorIs(t, link.Stop(), driver.ErrEnded)
			assert.Less(t, time.Since(began), 5*time.Second)
			require.Error(t, ended(t, link))
			assert.Equal(t, uint64(3), next[*driverv1alpha1.ActionEnd](t, l).GetId())
			assert.Empty(t, l.ch, "an action has one end")
		})
	}
}

func TestLink_ADeviceThatWentNeutralTakesNothingUntilAStop(t *testing.T) {
	link, l, g := opened(t, keyboard)
	g.say(says(&driverv1alpha1.WentNeutral{Epoch: 1}))
	next[*driverv1alpha1.WentNeutral](t, l)
	require.ErrorIs(t, link.Perform(numbered(1, action(keyboard)), time.Minute), driver.ErrNeutral)
	g.stops()
	require.NoError(t, link.Stop())
	require.NoError(t, link.Perform(numbered(1, action(keyboard)), time.Minute))
}

func TestLink_WentNeutralIsOfItsEpoch(t *testing.T) {
	link, l, g := opened(t, keyboard)
	g.stops()
	require.NoError(t, link.Stop())
	// It was sent before the stop, on the other connection.
	g.say(says(&driverv1alpha1.WentNeutral{Epoch: 1}))
	require.NoError(t, link.Perform(numbered(1, action(keyboard)), time.Minute))
	g.say(says(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
	require.IsType(t, &driverv1alpha1.ActionEnd{}, next[proto.Message](t, l), "nobody is told of the old one")
	require.NoError(t, link.Perform(numbered(2, action(keyboard)), time.Minute))

	stopped := make(chan error, 1)
	go func() { stopped <- link.Stop() }()
	require.NoError(t, g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: g.asked()}))
	g.say(says(&driverv1alpha1.WentNeutral{Epoch: 3}))
	g.say(says(&driverv1alpha1.ActionEnd{Id: 2, Outcome: driverv1alpha1.Outcome_OUTCOME_CANCELLED}))
	require.NoError(t, <-stopped)
	require.ErrorIs(t, link.Perform(numbered(3, action(keyboard)), time.Minute), driver.ErrNeutral, "it went neutral after that stop")
}

func TestLink_TellsTheDriverThatItIsAliveWhileAClientHolds(t *testing.T) {
	r := ready(keyboard)
	r.MaxSilence = durationpb.New(500 * time.Millisecond)
	link, g, err := open(t, driver.Config{Kind: keyboard, Listener: newTold()}, says(r))
	require.NoError(t, err)
	defer link.Close()
	g.listen()
	alive := func() (n int) {
		for end := time.After(500 * time.Millisecond); ; {
			select {
			case m := <-g.heard:
				if m.GetKeepAlive() != nil {
					n++
				}
			case <-end:
				return n
			}
		}
	}
	assert.Zero(t, alive())
	link.Hold(true)
	assert.GreaterOrEqual(t, alive(), 3)
	link.Hold(false)
	alive() // One may be on its way.
	assert.Zero(t, alive())
}

func TestLink_ADriverThatReadsNothingTakesABoundedAmount(t *testing.T) {
	link, l, _ := opened(t, computerapi.CapabilityMicrophone)
	require.NoError(t, link.Perform(numbered(1, action(computerapi.CapabilityMicrophone)), time.Minute))
	var err error
	sent := 0
	for ; err == nil && sent < 64; sent++ {
		err = link.Sound(1, &microphonev1alpha1.Sound{Samples: make([]byte, 512<<10)})
	}
	require.ErrorIs(t, err, driver.ErrBusy)
	assert.LessOrEqual(t, sent, 20)
	for id := uint64(2); id <= 1024; id++ {
		require.NoError(t, link.Perform(numbered(id, action(computerapi.CapabilityMicrophone)), time.Minute))
	}
	require.ErrorIs(t, link.Perform(numbered(1025, action(computerapi.CapabilityMicrophone)), time.Minute), driver.ErrBusy)

	require.ErrorIs(t, ended(t, link), os.ErrDeadlineExceeded, "it is not waited for without end")
	for id := uint64(1); id <= 1024; id++ {
		require.Equal(t, id, next[*driverv1alpha1.ActionEnd](t, l).GetId())
	}
}

func TestLink_AskingAgainPilesNothingUp(t *testing.T) {
	link, _, g := opened(t, computerapi.CapabilityElements)
	// More than the connection takes before the driver reads, so all that follows waits.
	long := &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: strings.Repeat("a", 1<<20-100)}}}
	require.NoError(t, link.Perform(numbered(1, &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: 1, Action: long}}}), time.Minute))
	const asked = 100_000
	for i := range asked {
		require.NoError(t, link.SendWhole())
		link.Cancel(1)
		if i == asked/2 {
			require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
		}
	}
	require.NoError(t, link.Err())
	g.listen()
	wholes, cancels, watched := 0, 0, false
	for last := uint64(0); last != asked; {
		m, open := <-g.heard
		require.True(t, open, "the connection ended")
		switch {
		case m.GetSendWhole() != nil:
			wholes, last = wholes+1, m.GetSendWhole().GetId()>>32
		case m.GetCancel() != nil:
			cancels++
		case m.GetWatch() != nil:
			watched = true
		}
	}
	assert.True(t, watched, "what is asked for after a watch comes after it")
	assert.Equal(t, 2, wholes, "one on each side of the watch")
	assert.Equal(t, 1, cancels)
	require.NoError(t, link.SendWhole())
	for m := range g.heard {
		if m.GetSendWhole() != nil {
			assert.EqualValues(t, asked+1, m.GetSendWhole().GetId()>>32, "one that was sent takes no other in")
			return
		}
	}
	require.Fail(t, "the connection ended")
}

func TestLink_RefusesWhatAClientAsksTooMuchOf(t *testing.T) {
	typing := func(id uint64, n int) *driverv1alpha1.Perform {
		return &driverv1alpha1.Perform{Id: id, Action: &driverv1alpha1.Perform_Keyboard{Keyboard: &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: strings.Repeat("a", n)}}}}}
	}
	link, _, _ := opened(t, keyboard)
	require.ErrorIs(t, link.Perform(typing(1, 1<<20), time.Minute), wire.ErrTooLong)
	var err error
	id := uint64(1)
	for ; err == nil && id < 16; id++ {
		err = link.Perform(typing(id, 1<<20-100), time.Minute)
	}
	require.ErrorIs(t, err, driver.ErrBusy)
	require.NoError(t, link.Err())
	link.Cancel(1)
	require.NoError(t, link.SendWhole(), "there is room for the host's own messages")

	speak, _, m := opened(t, computerapi.CapabilityMicrophone)
	m.listen()
	require.NoError(t, speak.Perform(numbered(1, action(computerapi.CapabilityMicrophone)), time.Minute))
	require.ErrorIs(t, speak.Sound(1, &microphonev1alpha1.Sound{Samples: make([]byte, 2<<20)}), wire.ErrTooLong)
	require.NoError(t, speak.Sound(1, &microphonev1alpha1.Sound{Samples: make([]byte, 100)}))
	for h := range m.heard {
		if s := h.GetMicrophoneSound(); s != nil {
			assert.Len(t, s.GetSound().GetSamples(), 100)
			return
		}
	}
	require.Fail(t, "the connection ended")
}

func TestLink_AGuestThatReadsNothingPilesNothingUp(t *testing.T) {
	link, l, g := opened(t, monitor)
	require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
	require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Off{}}))
	e := frame(nil)
	for ; e.Sequence <= 200_000; e.Sequence++ {
		e.GetFrame().GetSlot().Slot = uint32(e.Sequence % 3)
		if g.actions.Send(says(e)) != nil {
			break
		}
	}
	require.ErrorContains(t, ended(t, link), "did not give back")
	assert.Less(t, e.Sequence, uint64(20_000))
	assert.Empty(t, l.ch)
}

func TestLink_AFrameNobodyWatchesGoesBack(t *testing.T) {
	link, l, g := opened(t, monitor)
	g.listen()
	g.say(says(frame(nil)))
	for m := range g.heard {
		if m.GetReleaseSlot() != nil {
			assert.Equal(t, uint32(2), m.GetReleaseSlot().GetSlot())
			break
		}
	}
	assert.Empty(t, l.ch)
	link.Release(2) // It has it already.

	require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
	require.NoError(t, link.Perform(numbered(8, action(monitor)), time.Minute))
	e := frame(nil)
	e.Sequence, e.After = 2, []uint64{8, 8, 5, 1 << 60}
	g.say(says(e))
	assert.Equal(t, []uint64{8}, next[*driverv1alpha1.DriverEvent](t, l).GetAfter(), "an action is named once, and only one that was asked")
}

func TestRelayed_AnswersNothingThatNobodyWatches(t *testing.T) {
	r := driver.NewRelayed(computerapi.CapabilitySpeaker, nil)
	bytes := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		require.NoError(t, err)
		return b
	}
	_, err := r.Ready(bytes(ready(computerapi.CapabilitySpeaker)))
	require.NoError(t, err)
	event := func(n uint64) *driverv1alpha1.DriverEvent {
		e, err := r.Event(bytes(&driverv1alpha1.DriverEvent{Sequence: n, Event: &driverv1alpha1.DriverEvent_Sound{Sound: &speakerv1alpha1.Sound{}}}))
		require.NoError(t, err)
		return e
	}
	assert.Nil(t, event(1))
	require.NoError(t, r.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{}}}))
	assert.NotNil(t, event(2))
}

func TestCopy_ReadsTheRowsOfTheSlotAlone(t *testing.T) {
	m := memory(t)
	f := frame(nil).GetFrame()
	w, h, stride := int(f.GetSize().GetWidth())*4, int(f.GetSize().GetHeight()), int(f.GetStride())
	raw := make([]byte, 3<<20)
	for i := range raw {
		raw[i] = 0xee // What is beside the picture.
	}
	for y := range h {
		for x := range w {
			raw[2<<20+y*stride+x] = byte(y)
		}
	}
	require.NoError(t, os.WriteFile(m.Path, raw, 0o600))
	dst := make([]byte, w*h+1)
	require.NoError(t, m.Copy(dst, f, 0, h))
	for y := range h {
		for x := range w {
			require.Equal(t, byte(y), dst[y*w+x], "row %d", y)
		}
	}
	assert.Zero(t, dst[w*h], "nothing past the picture is written")
	require.Error(t, m.Copy(dst[:w*h-1], f, 0, h))
	require.Error(t, m.Copy(dst, f, 1, h))
	require.Error(t, m.Copy(dst, f, -1, h))
	require.NoError(t, m.Copy(dst, f, 5, 2))
	assert.Equal(t, []byte{5, 6}, []byte{dst[0], dst[w]}, "the rows from the one asked for")

	require.NoError(t, os.Truncate(m.Path, 2<<20+100))
	require.ErrorIs(t, m.Copy(dst, f, 0, h), io.EOF, "a file that was cut short is an error and ends nothing")
	assert.Equal(t, uint64(w*h), driver.PictureBytes(f.GetSize()))
}

// An empty message takes two bytes on the wire and many times that in memory, so the process's are counted
// before they are decoded.
func TestRelayed_DecodesNoMoreMessagesThanTheDeviceHas(t *testing.T) {
	encoded := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		require.NoError(t, err)
		return b
	}
	nodes := func(n int) []byte {
		tree := &elementsv1alpha1.Tree{}
		for id := range n {
			tree.Nodes = append(tree.Nodes, &elementsv1alpha1.Node{Id: uint32(id + 1), Bounds: &monitorv1alpha1.Rect{}})
		}
		return encoded(&driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Tree{Tree: tree}})
	}
	r := driver.NewRelayed(computerapi.CapabilityElements, nil)
	offer := ready(computerapi.CapabilityElements)
	offer.GetElements().MaxNodes = 1000
	_, err := r.Ready(encoded(offer))
	require.NoError(t, err)
	_, err = r.Event(nodes(1000))
	require.NoError(t, err, "as many as it offered, each with its bounds")
	_, err = r.Event(nodes(1200))
	require.ErrorIs(t, err, driver.ErrProtocol)
	require.ErrorContains(t, err, "messages inside")

	r = driver.NewRelayed(computerapi.CapabilitySpeaker, nil)
	offer = ready(computerapi.CapabilitySpeaker)
	offer.GetSpeaker().Formats = slices.Repeat([]*speakerv1alpha1.Format{{}}, 1000)
	_, err = r.Ready(encoded(offer))
	require.ErrorContains(t, err, "messages inside")
	_, err = r.End(slices.Repeat(encoded(&driverv1alpha1.ActionEnd{Applied: &driverv1alpha1.Applied{}}), 1000))
	require.ErrorContains(t, err, "messages inside")
	_, err = r.Progress(slices.Repeat(encoded(&driverv1alpha1.ActionProgress{Applied: &driverv1alpha1.Applied{}}), 1000))
	require.ErrorContains(t, err, "messages inside")
}

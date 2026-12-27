package drivertest

import (
	"crypto/rand"
	"encoding/binary"
	"io"
	"sync"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// host is the suite as the host of the driver, and everything the driver sent it.
type host struct {
	*suite
	actions, stop *wire.Conn
	ready         *driverv1alpha1.Ready
	pair          uint64
	epoch, id     uint64
	pool          uint64
	memory        io.ReaderAt
	slotBytes     int64
	slots         uint32

	mu       sync.Mutex
	messages []*driverv1alpha1.DriverMessage
	over     bool
	// holds keeps the slots of frames instead of giving them back.
	holds bool
}

const (
	forActions = driverv1alpha1.Channel_CHANNEL_ACTIONS
	forStop    = driverv1alpha1.Channel_CHANNEL_STOP
)

// newPair draws the number of a pair of connections.
func (s *suite) newPair() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint64(b[:]) | 1
}

func (s *suite) connect(channel driverv1alpha1.Channel, pair uint64) *wire.Conn {
	s.Helper()
	s.need(s.Dial != nil, "Dial")
	raw, err := s.Dial(s.Context())
	require.NoError(s, err)
	conn := wire.NewConn(raw, wire.MaxDriver)
	s.Cleanup(func() { _ = conn.Close() })
	require.NoError(s, conn.Send(&driverv1alpha1.Preamble{Kind: s.Kind, Channel: channel, Pair: pair}))
	return conn
}

// receive reads the next message of conn into m. A driver that sends none in time has its connection
// closed, so that the scenario fails and does not wait for ever.
func (s *suite) receive(conn *wire.Conn, m proto.Message) error {
	late := time.AfterFunc(s.wait(), func() { _ = conn.Close() })
	defer late.Stop()
	_, err := conn.Receive(m)
	return err
}

// open starts the device as a host does.
func (s *suite) open() *host {
	s.Helper()
	h := &host{suite: s, pair: s.newPair(), epoch: 1}
	h.actions, h.stop = s.connect(forActions, h.pair), s.connect(forStop, h.pair)
	settings := s.Settings
	if settings == "" {
		settings = "{}"
	}
	o := &driverv1alpha1.Open{Settings: settings, Epoch: h.epoch}
	if s.Kind == computerapi.CapabilityMonitor {
		s.need(s.Memory != nil, "Memory")
		o.Memory, h.memory = s.Memory()
		h.pool, h.slotBytes, h.slots = o.GetMemory().GetPool(), int64(o.GetMemory().GetSlotBytes()), o.GetMemory().GetSlots()
	}
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: o}})
	first := &driverv1alpha1.DriverMessage{}
	require.NoError(s, s.receive(h.actions, first))
	require.NotNil(s, first.GetReady(), "the driver answered Open with %v", first)
	h.ready = first.GetReady()
	go h.listen()
	return h
}

func (h *host) listen() {
	last := uint64(0)
	for {
		m := &driverv1alpha1.DriverMessage{}
		_, err := h.actions.Receive(m)
		h.mu.Lock()
		if err != nil {
			h.over = true
			h.mu.Unlock()
			return
		}
		if e := m.GetEvent(); e != nil {
			assert.Equal(h, last+1, e.GetSequence(), "the sequence counts the events")
			last = e.GetSequence()
			assert.NotZero(h, e.GetHappenedNs(), "an event says when it happened")
		}
		h.messages = append(h.messages, m)
		holds := h.holds
		h.mu.Unlock()
		if slot := m.GetEvent().GetFrame().GetSlot(); slot != nil && !holds {
			h.giveBack(slot.GetSlot())
		}
	}
}

// closed waits until the driver ends a connection it has sent nothing on.
func (s *suite) closed(conn *wire.Conn, within time.Duration) {
	s.Helper()
	ended := make(chan error, 1)
	go func() {
		m := &driverv1alpha1.DriverMessage{}
		_, err := conn.Receive(m)
		ended <- err
	}()
	select {
	case err := <-ended:
		require.Error(s, err, "the driver answers on a connection it has to close")
	case <-time.After(within):
		require.Fail(s, "the driver keeps a connection it has to close")
	}
}

func (h *host) isOver() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.over
}

func (h *host) giveBack(slot uint32) {
	_ = h.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_ReleaseSlot{ReleaseSlot: &driverv1alpha1.ReleaseSlot{Slot: slot}}})
}

func (h *host) send(m *driverv1alpha1.HostMessage) {
	h.Helper()
	require.NoError(h, h.actions.Send(m))
}

func (h *host) mark() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.messages)
}

// all answers the messages at or after from that are.
func (h *host) all(from int, are func(*driverv1alpha1.DriverMessage) bool) []*driverv1alpha1.DriverMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	var got []*driverv1alpha1.DriverMessage
	for _, m := range h.messages[min(from, len(h.messages)):] {
		if are(m) {
			got = append(got, m)
		}
	}
	return got
}

func (h *host) message(what string, from int, is func(*driverv1alpha1.DriverMessage) bool) *driverv1alpha1.DriverMessage {
	h.Helper()
	var got []*driverv1alpha1.DriverMessage
	h.eventually(what, func() bool {
		got = h.all(from, is)
		require.False(h, len(got) == 0 && h.isOver(), "the connection ended instead of %s", what)
		return len(got) > 0
	})
	return got[0]
}

func isEvent(m *driverv1alpha1.DriverMessage) bool { return m.GetEvent() != nil }

func isFrame(m *driverv1alpha1.DriverMessage) bool { return m.GetEvent().GetFrame() != nil }

// perform sends an action with ten seconds to begin, and answers its id.
func (h *host) perform(action any) uint64 {
	h.Helper()
	p := h.performing(action)
	h.sendPerform(p)
	return p.GetId()
}

func (h *host) sendPerform(p *driverv1alpha1.Perform) {
	h.Helper()
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: p}})
}

func (h *host) performing(action any) *driverv1alpha1.Perform {
	h.id++
	p := &driverv1alpha1.Perform{Id: h.id, Epoch: h.epoch, ValidFor: durationpb.New(10 * time.Second)}
	switch a := action.(type) {
	case *monitorv1alpha1.Action:
		p.Action = &driverv1alpha1.Perform_Monitor{Monitor: a}
	case *pointerv1alpha1.Action:
		p.Action = &driverv1alpha1.Perform_Pointer{Pointer: a}
	case *keyboardv1alpha1.Action:
		p.Action = &driverv1alpha1.Perform_Keyboard{Keyboard: a}
	case *microphonev1alpha1.Action:
		p.Action = &driverv1alpha1.Perform_Microphone{Microphone: a}
	case *driverv1alpha1.ElementsAction:
		p.Action = &driverv1alpha1.Perform_Elements{Elements: a}
	}
	return p
}

func endOf(id uint64) func(*driverv1alpha1.DriverMessage) bool {
	return func(m *driverv1alpha1.DriverMessage) bool { return m.GetActionEnd().GetId() == id }
}

// ended waits for the end of an action, which has to be want.
func (h *host) ended(id uint64, want driverv1alpha1.Outcome) *driverv1alpha1.ActionEnd {
	h.Helper()
	e := h.message("the end of an action", 0, endOf(id)).GetActionEnd()
	require.Equal(h, want.String(), e.GetOutcome().String(), "%s", e.GetDetail())
	return e
}

func (h *host) done(action any) uint64 {
	h.Helper()
	id := h.perform(action)
	h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE)
	return id
}

// halt stops the device and takes a new epoch.
func (h *host) halt() {
	h.Helper()
	require.NoError(h, h.stop.Send(&driverv1alpha1.StopRequest{Epoch: h.epoch + 1}))
	a := &driverv1alpha1.StopAnswer{}
	require.NoError(h, h.suite.receive(h.stop, a))
	require.Equal(h, h.epoch+1, a.GetEpoch())
	h.epoch++
}

func (h *host) watch() {
	h.Helper()
	w := &driverv1alpha1.Watch{}
	switch h.Kind {
	case computerapi.CapabilityMonitor:
		w.Watch = &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888}}}
	case computerapi.CapabilitySpeaker:
		w.Watch = &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{Format: h.ready.GetSpeaker().GetFormats()[0]}}
	case computerapi.CapabilityElements:
		w.Watch = &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}}
	}
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: w}})
}

func (h *host) pixels(slot *monitorv1alpha1.Slot) []byte {
	h.Helper()
	require.Equal(h, h.pool, slot.GetPool(), "a frame is in the memory Open named")
	require.Less(h, slot.GetSlot(), h.slots)
	require.LessOrEqual(h, int64(slot.GetLength()), h.slotBytes)
	data := make([]byte, slot.GetLength())
	_, err := io.ReadFull(io.NewSectionReader(h.memory, int64(slot.GetSlot())*h.slotBytes, h.slotBytes), data)
	require.NoError(h, err)
	return data
}

const (
	leftButton  = 0x110
	rightButton = 0x111
	keyA, keyB  = 30, 48
)

// pressing holds the first or the second of two things a pointer or a keyboard can hold.
func (h *host) pressing(second bool) (any, uint32) {
	if h.Kind == computerapi.CapabilityPointer {
		button := uint32(leftButton)
		if second {
			button = rightButton
		}
		return &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: button}}}, button
	}
	code := uint32(keyA)
	if second {
		code = keyB
	}
	return &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: code}}}}, code
}

// holding presses the first or the second, and answers everything the device then says it holds.
func (h *host) holding(second bool) []uint32 {
	h.Helper()
	from := h.mark()
	action, _ := h.pressing(second)
	id := h.done(action)
	e := h.message("the device's state", from, func(m *driverv1alpha1.DriverMessage) bool {
		return m.GetEvent().GetPointer() != nil || m.GetEvent().GetKeyboard() != nil
	}).GetEvent()
	assert.Contains(h, e.GetAfter(), id, "a state names the action it shows the effect of")
	return append(e.GetPointer().GetHeld(), e.GetKeyboard().GetHeld()...)
}

func typing(text string) *keyboardv1alpha1.Action {
	return &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: text}}}
}

func (h *host) speaking() *microphonev1alpha1.Action {
	return &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: h.ready.GetMicrophone().GetFormats()[0]}}}
}

func (h *host) sound(id, position, samples uint64, last bool) {
	h.Helper()
	channels := uint64(h.ready.GetMicrophone().GetFormats()[0].GetChannels())
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_MicrophoneSound{MicrophoneSound: &driverv1alpha1.MicrophoneSound{
		Id: id, Sound: &microphonev1alpha1.Sound{Position: position, Samples: make([]byte, samples*2*channels), Last: last},
	}}})
}

// begun is a Speak that began to be heard and has half a second of sound.
func (h *host) begun() uint64 {
	h.Helper()
	return h.begunWith(time.Second / 2)
}

// begunWith is a Speak that began to be heard and has sound for long, or for as long as the driver
// takes ahead.
func (h *host) begunWith(long time.Duration) uint64 {
	h.Helper()
	id := h.perform(h.speaking())
	rate := uint64(h.ready.GetMicrophone().GetFormats()[0].GetRate())
	h.sound(id, 0, min(uint64(long.Seconds()*float64(rate)), uint64(h.ready.GetMicrophone().GetMaxAhead())), false)
	h.message("a Speak's progress", 0, func(m *driverv1alpha1.DriverMessage) bool {
		return m.GetActionProgress().GetId() == id && m.GetActionProgress().GetApplied().GetMicrophone().GetHeard() > 0
	})
	return id
}

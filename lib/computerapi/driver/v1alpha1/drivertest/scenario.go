package drivertest

import (
	"fmt"
	"slices"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func checkOpen(s *suite) {
	h := s.open()
	described := map[string]bool{
		computerapi.CapabilityMonitor:    h.ready.GetMonitor() != nil,
		computerapi.CapabilityPointer:    h.ready.GetPointer() != nil,
		computerapi.CapabilityKeyboard:   h.ready.GetKeyboard() != nil,
		computerapi.CapabilitySpeaker:    h.ready.GetSpeaker() != nil,
		computerapi.CapabilityMicrophone: h.ready.GetMicrophone() != nil,
		computerapi.CapabilityElements:   h.ready.GetElements() != nil,
	}
	assert.True(s, described[s.Kind], "Ready describes the device")
	if s.Kind != computerapi.CapabilitySpeaker {
		silence := h.ready.GetMaxSilence().AsDuration()
		assert.GreaterOrEqual(s, silence, 500*time.Millisecond)
		assert.LessOrEqual(s, silence, 5*time.Second)
	}
	for _, size := range []*monitorv1alpha1.Size{h.ready.GetMonitor().GetSize(), h.ready.GetMonitor().GetMaxSize()} {
		assert.LessOrEqual(s, max(size.GetWidth(), size.GetHeight()), uint32(16384), "a picture is at most 16384 pixels wide and high")
	}
	other := *s
	other.Kind = "teleporter/v1alpha1"
	conn := other.connect(forActions, s.newPair())
	_ = conn.Send(opening())
	m := &driverv1alpha1.DriverMessage{}
	err := s.receive(conn, m)
	assert.True(s, err != nil || m.GetFault() != nil, "a driver serves its own device alone")
	s.closed(s.connect(forActions, 0), s.wait())
	assert.False(s, h.isOver(), "a connection for another device, or of no pair, ends none of this one's")
}

func opening() *driverv1alpha1.HostMessage {
	return &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: &driverv1alpha1.Open{Settings: "{}", Epoch: 1}}}
}

func checkNoStop(s *suite) {
	conn := s.connect(forActions, s.newPair())
	require.NoError(s, conn.Send(opening()))
	perform := &host{suite: s, epoch: 1}
	_ = conn.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: perform.performing(typing("a"))}})
	s.closed(conn, 5*time.Second+s.wait())
	s.open()
}

func checkOldPair(s *suite) {
	first, second := s.open(), s.open()
	first.eventually("the first host's connection to end", first.isOver)
	second.holding(false)
	_ = first.actions.Close()
	_ = first.stop.Close()
	s.closed(s.connect(forStop, first.pair), s.wait())
	s.sleep(100 * time.Millisecond)
	_, a := second.pressing(false)
	_, b := second.pressing(true)
	assert.ElementsMatch(s, []uint32{a, b}, second.holding(true), "the end of the old pair does nothing to the new one")
	second.halt()
}

func checkOpenRefused(s *suite) {
	pair := s.newPair()
	conn := s.connect(forActions, pair)
	s.connect(forStop, pair)
	require.NoError(s, conn.Send(opening()))
	m := &driverv1alpha1.DriverMessage{}
	require.NoError(s, s.receive(conn, m))
	require.NotEmpty(s, m.GetFault().GetDetail(), "a monitor with no memory says why it cannot start")
	s.closed(conn, s.wait())
}

func checkBounds(s *suite) {
	h := s.open()
	// But for its length the driver would take it, and ignore the field it does not know.
	long := &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}}
	long.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 1999, protowire.BytesType), make([]byte, wire.MaxDriver)))
	data, err := proto.Marshal(long)
	require.NoError(s, err)
	_ = h.actions.SendBytes(data)
	h.eventually("the connection to end after a message above the bound", h.isOver)
	s.open()
}

func checkOneHost(s *suite) {
	first, second := s.open(), s.open()
	first.eventually("the first host's connection to end", first.isOver)
	assert.False(s, second.isOver())
	if s.Kind == computerapi.CapabilityKeyboard || s.Kind == computerapi.CapabilityPointer {
		_, code := second.pressing(true)
		assert.Equal(s, []uint32{code}, second.holding(true))
	}
}

// letGo waits until a program sees nothing held. No new pair and no stop came meanwhile, since either
// makes the device neutral by itself and would hide a driver that waited for it.
func (s *suite) letGo(why string) {
	s.Helper()
	s.eventually(why, func() bool { return len(s.Held()) == 0 })
}

// holdsFirst has the device hold the first of two things, as a program sees too.
func (h *host) holdsFirst() {
	h.Helper()
	h.need(h.Held != nil, "Held")
	h.holding(false)
	_, code := h.pressing(false)
	h.eventually("the press to be seen", func() bool { return slices.Equal(h.Held(), []uint32{code}) })
}

func checkActionsEnd(s *suite) {
	h := s.open()
	h.holdsFirst()
	require.NoError(s, h.actions.Close())
	s.letGo("the device to let go with no host")
	again := s.open()
	_, code := again.pressing(true)
	assert.Equal(s, []uint32{code}, again.holding(true), "nothing is held after the connection ended")
}

func checkStopEnds(s *suite) {
	h := s.open()
	h.holdsFirst()
	require.NoError(s, h.stop.Close())
	s.letGo("the device to let go with no stop connection")
	h.eventually("the actions connection to end with the stop connection", h.isOver)
	again := s.open()
	_, code := again.pressing(true)
	assert.Equal(s, []uint32{code}, again.holding(true), "nothing is held after the stop connection ended")
}

func checkSpeakStopEnds(s *suite) {
	h := s.open()
	h.begun()
	require.NoError(s, h.stop.Close())
	h.eventually("the actions connection to end with the stop connection", h.isOver)
	s.open().begun()
}

func checkStop(s *suite) {
	h := s.open()
	h.holding(false)
	action, _ := h.pressing(false)
	old := h.performing(action)
	h.halt()
	h.sendPerform(old)
	h.ended(old.GetId(), driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH)
	_, second := h.pressing(true)
	assert.Equal(s, []uint32{second}, h.holding(true), "a stop lets everything go, and nothing old is done after it")
}

func checkStopAtOnce(s *suite) {
	h := s.open()
	running := h.begunWith(2 * time.Second)
	var waiting []uint64
	for range 3 {
		waiting = append(waiting, h.perform(h.speaking()))
	}
	sent := time.Now()
	h.halt()
	assert.Less(s, time.Since(sent), time.Second, "a stop waits for no action")
	assert.NotZero(s, h.ended(running, driverv1alpha1.Outcome_OUTCOME_CANCELLED).GetApplied().GetMicrophone().GetHeard())
	for _, id := range waiting {
		// One that the driver read after the stop is of the old epoch.
		outcome := h.message("the end of an action that waited", 0, endOf(id)).GetActionEnd().GetOutcome()
		assert.Contains(s, []driverv1alpha1.Outcome{driverv1alpha1.Outcome_OUTCOME_CANCELLED, driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH}, outcome)
	}
}

func checkSilence(s *suite) {
	h := s.open()
	h.halt()
	silence := h.ready.GetMaxSilence().AsDuration()
	h.holdsFirst()
	for range 6 {
		s.sleep(silence / 3)
		h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}})
	}
	went := func(m *driverv1alpha1.DriverMessage) bool { return m.GetWentNeutral() != nil }
	assert.Empty(s, h.all(0, went), "a host that is heard keeps the device")
	assert.Equal(s, h.epoch, h.message("the device to go neutral by itself", 0, went).GetWentNeutral().GetEpoch(), "it names the epoch it went neutral in")
	s.letGo("the device to let go in the silence")
	action, second := h.pressing(true)
	h.ended(h.perform(action), driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH)
	h.halt()
	assert.Equal(s, []uint32{second}, h.holding(true))
}

func checkSpeakSilence(s *suite) {
	h := s.open()
	id := h.begun()
	h.message("the device to go neutral by itself", 0, func(m *driverv1alpha1.DriverMessage) bool { return m.GetWentNeutral() != nil })
	said := h.all(0, func(m *driverv1alpha1.DriverMessage) bool { return m.GetWentNeutral() != nil || endOf(id)(m) })
	require.Len(s, said, 2)
	assert.Equal(s, driverv1alpha1.Outcome_OUTCOME_CANCELLED.String(), said[0].GetActionEnd().GetOutcome().String(), "the end comes before WentNeutral")
}

func checkTree(s *suite) {
	s.need(s.Fill != nil, "Fill")
	h := s.open()
	h.watch()
	most := int(h.ready.GetElements().GetMaxNodes())
	require.Positive(s, most)
	h.message("a tree", 0, isTree)
	s.Fill()
	asked := time.Now()
	isCut := func(m *driverv1alpha1.DriverMessage) bool { return m.GetEvent().GetTree().GetCut() }
	for len(h.all(0, isCut)) == 0 && time.Since(asked) < 15*time.Second {
		s.sleep(2 * time.Millisecond)
	}
	took := time.Since(asked)
	s.sleep(500 * time.Millisecond)
	told := ""
	for _, m := range h.all(0, isTree) {
		tree := m.GetEvent().GetTree()
		told += fmt.Sprintf("  happened %d read %v nodes %d cut %t\n", m.GetEvent().GetHappenedNs(), time.Duration(tree.GetReadNs()), len(tree.GetNodes()), tree.GetCut())
	}
	fmt.Printf("MEASURE tree: cut after %v\n%s", took, told)
	if len(h.all(0, isCut)) == 0 {
		trees := h.all(0, isTree)
		for i, n := range trees[len(trees)-1].GetEvent().GetTree().GetNodes() {
			if i < 60 {
				fmt.Printf("  node %d in %d %s %q %q %v\n", n.GetId(), n.GetParent(), n.GetRole(), n.GetName(), n.GetValue(), n.GetBounds())
			}
		}
		s.Change()
		s.sleep(5 * time.Second)
		for _, m := range h.all(0, isTree)[len(trees):] {
			tree := m.GetEvent().GetTree()
			fmt.Printf("  after a change: happened %d nodes %d cut %t\n", m.GetEvent().GetHappenedNs(), len(tree.GetNodes()), tree.GetCut())
		}
	}
	full := h.message("a tree that was cut", 0, isCut)
	for _, m := range append(h.all(0, isTree), full) {
		tree := m.GetEvent().GetTree()
		assert.LessOrEqual(s, len(tree.GetNodes()), most)
		assert.LessOrEqual(s, proto.Size(tree), 1_000_000)
		assert.NotZero(s, tree.GetReadNs())
		assert.LessOrEqual(s, tree.GetReadNs(), uint64(time.Minute))
		named := map[uint32]bool{0: true}
		for _, n := range tree.GetNodes() {
			require.True(s, named[n.GetParent()], "the parent of node %d comes before it", n.GetId())
			require.False(s, named[n.GetId()], "%d names one node", n.GetId())
			named[n.GetId()] = true
		}
	}
}

func checkOrder(s *suite) {
	h := s.open()
	var ids []uint64
	for _, text := range []string{"a", "bb", "ccc"} {
		ids = append(ids, h.perform(typing(text)))
	}
	for i, id := range ids {
		assert.Equal(s, uint32(i+1), h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE).GetApplied().GetKeyboard().GetTextBytes(), "an end says what was entered")
	}
	// The stop's answer comes after the ends of everything before it.
	h.halt()
	s.sleep(50 * time.Millisecond)
	ends := h.all(0, func(m *driverv1alpha1.DriverMessage) bool { return m.GetActionEnd() != nil })
	require.Len(s, ends, len(ids), "an action ends once")
	for i, e := range ends {
		assert.Equal(s, ids[i], e.GetActionEnd().GetId(), "actions are done in the order they came")
	}
}

func checkExpiry(s *suite) {
	h := s.open()
	running := h.begun()
	late := h.performing(h.speaking())
	late.ValidFor = durationpb.New(100 * time.Millisecond)
	h.sendPerform(late)
	s.sleep(200 * time.Millisecond)
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Cancel{Cancel: &driverv1alpha1.Cancel{Id: running}}})
	h.sound(late.GetId(), 0, 0, true)
	h.ended(running, driverv1alpha1.Outcome_OUTCOME_CANCELLED)
	h.ended(late.GetId(), driverv1alpha1.Outcome_OUTCOME_EXPIRED)
}

func checkSpeak(s *suite) {
	h := s.open()
	piece := uint64(h.ready.GetMicrophone().GetFormats()[0].GetRate() / 20)
	id := h.perform(h.speaking())
	h.sound(id, 0, piece, false)
	h.sound(id, piece, piece, true)
	assert.Equal(s, 2*piece, h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE).GetApplied().GetMicrophone().GetHeard())
}

func checkState(s *suite) {
	h := s.open()
	_, first := h.pressing(false)
	_, second := h.pressing(true)
	assert.Equal(s, []uint32{first}, h.holding(false))
	assert.ElementsMatch(s, []uint32{first, second}, h.holding(true))
	if s.Kind != computerapi.CapabilityPointer {
		return
	}
	to := &pointerv1alpha1.Position{X: 7, Y: 9}
	id := h.perform(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Move{Move: &pointerv1alpha1.Move{To: to}}})
	at := h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE).GetApplied().GetPointer().GetPosition()
	assert.Equal(s, [2]uint32{7, 9}, [2]uint32{at.GetX(), at.GetY()})
}

func after(id uint64) func(*driverv1alpha1.DriverMessage) bool {
	return func(m *driverv1alpha1.DriverMessage) bool {
		return slices.Contains(m.GetEvent().GetAfter(), id)
	}
}

func checkResize(s *suite) {
	h := s.open()
	h.watch()
	first := h.message("a frame", 0, isFrame).GetEvent().GetFrame()
	want := &monitorv1alpha1.Size{Width: first.GetSize().GetWidth() - 16, Height: first.GetSize().GetHeight() - 16}
	id := h.perform(&monitorv1alpha1.Action{Action: &monitorv1alpha1.Action_Resize{Resize: &monitorv1alpha1.Resize{Size: want}}})
	got := h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE).GetApplied().GetMonitor().GetSize()
	next := h.message("a frame after the resize", 0, after(id)).GetEvent().GetFrame()
	assert.Equal(s, [2]uint32{got.GetWidth(), got.GetHeight()}, [2]uint32{next.GetSize().GetWidth(), next.GetSize().GetHeight()}, "the end says the size the monitor has")
}

func isTree(m *driverv1alpha1.DriverMessage) bool { return m.GetEvent().GetTree() != nil }

// textField answers the first tree, and the action that sets the value of its text field, as one that
// names the tree with the sequence given.
func (h *host) textField() (*driverv1alpha1.DriverEvent, func(tree uint64) *driverv1alpha1.ElementsAction) {
	h.Helper()
	tree := h.message("a tree", 0, isTree).GetEvent()
	node := uint32(0)
	for _, n := range tree.GetTree().GetNodes() {
		if n.GetRole() == "textbox" {
			node = n.GetId()
		}
	}
	require.NotZero(h, node, "the tested elements show a text field")
	return tree, func(tree uint64) *driverv1alpha1.ElementsAction {
		return &driverv1alpha1.ElementsAction{Tree: tree, Action: &elementsv1alpha1.Action{
			Node: node, Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: "set"}},
		}}
	}
}

// checkManyActions does more actions than one event names while nothing is watched.
func checkManyActions(s *suite) {
	const most = 4096
	h := s.open()
	h.watch()
	tree, setting := h.textField()
	h.send(watchOff())
	// What was under way may still come.
	s.sleep(100 * time.Millisecond)
	from := h.mark()
	var ids []uint64
	for len(ids) < most+64 {
		for range 64 {
			ids = append(ids, h.perform(setting(tree.GetSequence())))
		}
		h.ended(ids[len(ids)-1], driverv1alpha1.Outcome_OUTCOME_DONE)
	}
	h.watch()
	e := h.message("a tree after the actions", from, isTree).GetEvent()
	assert.Equal(s, ids[len(ids)-most:], slices.Sorted(slices.Values(e.GetAfter())), "an event names the latest of the actions")
	ended := map[uint64]bool{}
	for _, m := range h.all(from, func(*driverv1alpha1.DriverMessage) bool { return true }) {
		if isTree(m) {
			break
		}
		ended[m.GetActionEnd().GetId()] = true
	}
	for _, id := range ids[:len(ids)-most] {
		assert.True(s, ended[id], "action %d is left out and had not ended before the event", id)
	}
}

func checkSetValue(s *suite) {
	h := s.open()
	h.watch()
	tree, setting := h.textField()
	set := func(tree uint64) uint64 { return h.perform(setting(tree)) }
	h.ended(set(tree.GetSequence()+1000), driverv1alpha1.Outcome_OUTCOME_FAILED)
	id := set(tree.GetSequence())
	h.ended(id, driverv1alpha1.Outcome_OUTCOME_DONE)
	next := h.message("a tree after the action", 0, after(id)).GetEvent().GetTree()
	h.ended(set(tree.GetSequence()), driverv1alpha1.Outcome_OUTCOME_DONE)
	for _, n := range next.GetNodes() {
		if n.GetRole() == "textbox" {
			assert.Equal(s, "set", n.GetValue())
		}
	}
}

func watchOff() *driverv1alpha1.HostMessage {
	return &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}}}}
}

func checkWatch(s *suite) {
	h := s.open()
	if s.Kind != computerapi.CapabilitySpeaker {
		s.need(s.Change != nil, "Change")
		s.Change()
	}
	s.sleep(100 * time.Millisecond)
	assert.Empty(s, h.all(0, isEvent), "nothing is observed before Watch")
	h.watch()
	h.message("an event", 0, isEvent)
	h.send(watchOff())
	// What was under way may still come.
	s.sleep(100 * time.Millisecond)
	from := h.mark()
	if s.Kind != computerapi.CapabilitySpeaker {
		s.Change()
	}
	s.sleep(100 * time.Millisecond)
	assert.Empty(s, h.all(from, isEvent), "nothing is observed after Off")
}

// checkSound looks at the positions of what a host that reads everything gets: they have no gap.
func checkSound(s *suite) {
	h := s.open()
	format := h.ready.GetSpeaker().GetFormats()[0]
	h.watch()
	frame := 2 * int(format.GetChannels())
	s.eventually("half a second of sound", func() bool {
		require.False(s, h.isOver(), "the connection ended instead of a sound")
		end := uint64(0)
		for _, m := range h.all(0, isEvent) {
			sound := m.GetEvent().GetSound()
			require.Zero(s, len(sound.GetSamples())%frame, "a piece has as many samples of each channel")
			require.Equal(s, end, sound.GetPosition(), "a piece begins where the one before it ended")
			end += uint64(len(sound.GetSamples()) / frame)
		}
		return end >= uint64(format.GetRate())/2
	})
}

func checkSlots(s *suite) {
	s.need(s.Change != nil, "Change")
	h := s.open()
	h.holds = true
	h.watch()
	require.GreaterOrEqual(s, h.slots, uint32(2))
	kept := map[uint32][]byte{}
	var first *monitorv1alpha1.Frame
	for n := range int(h.slots) {
		h.eventually("a frame in a free slot", func() bool { return len(h.all(0, isFrame)) > n })
		f := h.all(0, isFrame)[n].GetEvent().GetFrame()
		require.NotContains(s, kept, f.GetSlot().GetSlot(), "a slot that is held came again")
		assert.Equal(s, uint64(f.GetStride())*uint64(f.GetSize().GetHeight()), f.GetSlot().GetLength())
		kept[f.GetSlot().GetSlot()] = h.pixels(f.GetSlot())
		if first == nil {
			first = f
		}
		s.Change()
	}
	s.Change()
	s.sleep(100 * time.Millisecond)
	require.Len(s, h.all(0, isFrame), int(h.slots), "frames go on although every slot is held")
	for slot, data := range kept {
		assert.Equal(s, data, h.pixels(&monitorv1alpha1.Slot{Pool: h.pool, Slot: slot, Length: uint64(len(data))}), "slot %d was written while it was held", slot)
	}
	h.giveBack(first.GetSlot().GetSlot())
	h.eventually("the newest frame", func() bool { return len(h.all(0, isFrame)) > int(h.slots) })
	next := h.all(0, isFrame)[h.slots].GetEvent().GetFrame()
	assert.Equal(s, first.GetSlot().GetSlot(), next.GetSlot().GetSlot())
	assert.NotZero(s, next.GetSkipped(), "the frames left out are counted")
	assert.NotEqual(s, kept[next.GetSlot().GetSlot()], h.pixels(next.GetSlot()))
}

func checkRedraw(s *suite) {
	s.need(s.Change != nil, "Change")
	h := s.open()
	h.watch()
	h.message("a frame", 0, isFrame)
	s.sleep(100 * time.Millisecond)
	from := h.mark()
	s.Change()
	f := h.message("a frame of the redraw", from, isFrame).GetEvent().GetFrame()
	s.sleep(100 * time.Millisecond)
	assert.Len(s, h.all(from, isFrame), 1, "the parts of one redraw come as one frame")
	assert.NotEmpty(s, f.GetDamage(), "a frame lists what changed")
}

func checkSendWhole(s *suite) {
	h := s.open()
	h.watch()
	h.message("an event", 0, isEvent)
	s.sleep(100 * time.Millisecond)
	from := h.mark()
	ask := func(id uint64) {
		h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_SendWhole{SendWhole: &driverv1alpha1.SendWhole{Id: id}}})
	}
	answers := func(id uint64) func(*driverv1alpha1.DriverMessage) bool {
		return func(m *driverv1alpha1.DriverMessage) bool { return m.GetEvent().GetAnswers() == id }
	}
	ask(1)
	e := h.message("all of it, although nothing changed", from, answers(1)).GetEvent()
	ask(2)
	ask(3)
	h.message("the answer that stands for the latest", from, answers(3))
	if s.Kind == computerapi.CapabilityMonitor {
		assert.True(s, e.GetFrame().GetWhole())
	}
}

func checkUnknownFields(s *suite) {
	h := s.open()
	action, _ := h.pressing(false)
	p := h.performing(action)
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 1999, protowire.VarintType), 1)
	if key := p.GetKeyboard().GetPress(); key != nil {
		key.GetKey().ProtoReflect().SetUnknown(unknown)
	} else {
		p.GetPointer().GetPress().ProtoReflect().SetUnknown(unknown)
	}
	h.sendPerform(p)
	h.ended(p.GetId(), driverv1alpha1.Outcome_OUTCOME_FAILED)
	alive := &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}}
	alive.ProtoReflect().SetUnknown(unknown)
	h.send(alive)
	_, second := h.pressing(true)
	assert.Equal(s, []uint32{second}, h.holding(true), "nothing of a refused action was done, and an unknown field elsewhere is ignored")
}

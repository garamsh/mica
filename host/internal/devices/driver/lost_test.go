package driver_test

import (
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

// stuffed gives a message a field of n bytes that the host does not know.
func stuffed[T proto.Message](m T, n int) T {
	m.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 1000, protowire.BytesType), make([]byte, n)))
	return m
}

func treeOf(n int) *driverv1alpha1.DriverEvent_Tree {
	return &driverv1alpha1.DriverEvent_Tree{Tree: &elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Name: string(make([]byte, n))}}}}
}

// What a stop leaves out is what comes above the bounds of a second, so the tests of it run in a bubble:
// on a busy machine nothing would be above them.

// stopped stops the device while its driver says what flood does, with an action that runs whose end
// comes behind it.
func stopped(t *testing.T, link *driver.Link, g *guest, id uint64, kind string, flood func()) {
	t.Helper()
	require.NoError(t, link.Perform(numbered(id, action(kind)), time.Minute))
	done := make(chan struct{})
	go func() {
		defer close(done)
		epoch := g.asked()
		flood()
		_ = g.actions.Send(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_CANCELLED}))
		_ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: epoch})
	}()
	require.NoError(t, link.Stop())
	<-done
}

// A driver whose program changes much is stopped while a client waits for a whole tree.
func TestStop_WhatItLeavesOutIsAnsweredAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, l, g := piped(t, computerapi.CapabilityElements)
		g.listen()
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
		require.NoError(t, link.Perform(numbered(1, action(computerapi.CapabilityElements)), time.Minute))
		require.NoError(t, link.SendWhole())
		sequence, asked := uint64(0), uint64(0)
		say := func(after []uint64, answers uint64) {
			sequence++
			g.say(says(&driverv1alpha1.DriverEvent{Sequence: sequence, After: after, Answers: answers, Event: treeOf(900_000)}))
		}
		whole := func() {
			for m := range g.heard {
				if w := m.GetSendWhole(); w != nil {
					require.Greater(t, w.GetId(), asked)
					asked = w.GetId()
					return
				}
			}
			require.Fail(t, "the connection ended")
		}
		whole()
		for range 5 {
			say(nil, 0)
		}
		stopped(t, link, g, 2, computerapi.CapabilityElements, func() {
			say(nil, 0)
			say(nil, 0)
			_ = g.actions.Send(says(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
			say([]uint64{1}, asked)
		})
		whole()
		say([]uint64{2}, asked)

		var after []uint64
		for told, last := 0, uint64(0); last < sequence; told++ {
			e := next[*driverv1alpha1.DriverEvent](t, l)
			assert.Greater(t, e.GetSequence(), last)
			last, after = e.GetSequence(), append(after, e.GetAfter()...)
			if last == sequence {
				assert.EqualValues(t, 1, e.GetAnswers(), "the client's first SendWhole")
				assert.Less(t, told, 8, "control: the stop left some out")
			}
		}
		assert.Equal(t, []uint64{1, 2}, after)

		// Nothing was left out of this one, so nothing is asked for.
		stopped(t, link, g, 3, computerapi.CapabilityElements, func() {})
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
		for m := range g.heard {
			require.Nil(t, m.GetSendWhole())
			if m.GetWatch() != nil {
				break
			}
		}
		require.NoError(t, link.SendWhole())
		whole()
		assert.EqualValues(t, 2, asked>>32, "the client's second")
		assert.Zero(t, asked&math.MaxUint32)
	})
}

func TestStop_CountsThePicturesItLeavesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, l, g := piped(t, monitor)
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
		g.listen()
		sequence := uint64(0)
		send := func(slot uint32, bytes int) {
			e := frame(func(f *monitorv1alpha1.Frame) { f.GetSlot().Slot, f.Skipped = slot, 2 })
			sequence++
			e.Sequence = sequence
			g.say(says(stuffed(e, bytes)))
		}
		wholes := 0
		returned := func() {
			for m := range g.heard {
				if m.GetSendWhole() != nil {
					wholes++
				}
				if m.GetReleaseSlot() != nil {
					return
				}
			}
			require.Fail(t, "the connection ended")
		}
		var skipped uint64
		take := func() *monitorv1alpha1.Frame {
			f := next[*driverv1alpha1.DriverEvent](t, l).GetFrame()
			skipped += f.GetSkipped() + 1
			link.Release(f.GetSlot().GetSlot())
			return f
		}
		for range 5 {
			send(0, 1<<20-1000)
			assert.NotEmpty(t, take().GetDamage())
			returned()
		}
		stopped(t, link, g, 1, monitor, func() {
			for slot := range uint32(3) {
				send(slot, 1000)
			}
		})
		for range 3 {
			returned()
		}
		send(0, 0)
		f := take()
		assert.Empty(t, f.GetDamage(), "it is since a picture nobody was given")
		assert.EqualValues(t, 3*sequence, skipped, "each picture was told of or is counted")
		send(1, 0)
		assert.NotEmpty(t, take().GetDamage())
		assert.EqualValues(t, 3*sequence, skipped)
		returned()
		returned()
		assert.Equal(t, 1, wholes, "a whole one is asked for once")
	})
}

// A state cannot be asked for, so the latest is told once the stop is over.
func TestStop_TellsTheLatestStateItLeftOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, l, g := piped(t, keyboard)
		require.NoError(t, link.Perform(numbered(1, action(keyboard)), time.Minute))
		g.say(says(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
		sequence := uint64(0)
		send := func(after []uint64, held ...uint32) {
			sequence++
			_ = g.actions.Send(says(&driverv1alpha1.DriverEvent{Sequence: sequence, After: after, Event: &driverv1alpha1.DriverEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{Held: held}}}))
		}
		const many = 2000
		stopped(t, link, g, 2, keyboard, func() {
			for range many {
				send(nil, 30)
			}
			send([]uint64{1}, 31)
			send(nil, 32)
		})
		told, after := 0, []uint64(nil)
		for e := (&driverv1alpha1.DriverEvent{}); e.GetSequence() != sequence; told++ {
			e = next[*driverv1alpha1.DriverEvent](t, l)
			after = append(after, e.GetAfter()...)
			if e.GetSequence() == sequence {
				assert.Equal(t, []uint32{32}, e.GetKeyboard().GetHeld())
			}
		}
		assert.Equal(t, []uint64{1}, after)
		assert.Less(t, told, many, "control: the stop left some out")
		send(nil, 33)
		e := next[*driverv1alpha1.DriverEvent](t, l)
		assert.Equal(t, []uint32{33}, e.GetKeyboard().GetHeld())
		assert.Empty(t, e.GetAfter())
		stopped(t, link, g, 3, keyboard, func() {})
		send(nil, 34)
		assert.Equal(t, []uint32{34}, next[*driverv1alpha1.DriverEvent](t, l).GetKeyboard().GetHeld(), "the state left out is told once")
	})
}

// A piece of sound is stood for by no later one, and no action of a speaker is waited for.
func TestStop_LeavesOutNoSound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link, l, g := piped(t, speaker)
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{}}))
		const pieces = 12
		go func() {
			for n := uint64(1); n <= pieces; n++ {
				s := &speakerv1alpha1.Sound{Position: n, Samples: make([]byte, 512<<10)}
				_ = g.actions.Send(says(&driverv1alpha1.DriverEvent{Sequence: n, Event: &driverv1alpha1.DriverEvent_Sound{Sound: s}}))
			}
		}()
		go func() {
			epoch := g.asked()
			time.Sleep(700 * time.Millisecond) // The burst is used up by then.
			_ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: epoch})
		}()
		require.NoError(t, link.Stop())
		for n := range uint64(pieces) {
			assert.Equal(t, n+1, next[*driverv1alpha1.DriverEvent](t, l).GetSequence())
		}
	})
}

func TestLink_TellsNothingTheHostDoesNotKnow(t *testing.T) {
	link, l, g := opened(t, computerapi.CapabilityElements)
	require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
	require.NoError(t, link.Perform(numbered(1, action(computerapi.CapabilityElements)), time.Minute))
	e := &driverv1alpha1.DriverEvent{Sequence: 1, Event: treeOf(10)}
	want := proto.CloneOf(e)
	stuffed(stuffed(e, 1000).GetTree().GetNodes()[0], 1000)
	g.say(says(e))
	assert.True(t, proto.Equal(want, next[*driverv1alpha1.DriverEvent](t, l)))
	g.say(says(stuffed(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}, 1000)))
	assert.True(t, proto.Equal(&driverv1alpha1.ActionEnd{Id: 1, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}, next[*driverv1alpha1.ActionEnd](t, l)))
}

// A client gives as many long actions as wait at most, and then looks at the elements.
func TestLink_AWatchHasRoomBehindTheActions(t *testing.T) {
	link, _, _ := opened(t, computerapi.CapabilityElements)
	var err error
	for id := uint64(1); err == nil; id++ {
		long := &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: string(make([]byte, 100_000))}}}
		err = link.Perform(numbered(id, &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: 1, Action: long}}}), time.Minute)
	}
	require.ErrorIs(t, err, driver.ErrBusy)
	for range 1000 {
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
	}
}

// A process a guest broke into may say more than a Link lets through.
func TestRelayed_LeavesOutWhatTheHostDoesNotKnow(t *testing.T) {
	r := driver.NewRelayed(computerapi.CapabilityElements, nil)
	raw := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		require.NoError(t, err)
		return b
	}
	_, err := r.Ready(raw(ready(computerapi.CapabilityElements)))
	require.NoError(t, err)
	require.NoError(t, r.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
	e := &driverv1alpha1.DriverEvent{Sequence: 1, Event: treeOf(10)}
	want := proto.CloneOf(e)
	stuffed(e.GetTree().GetNodes()[0], 1000)
	got, err := r.Event(raw(e))
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, got))
}

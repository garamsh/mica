package driver_test

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

// counted is a Listener that counts.
type counted struct{ events, ends, progress, neutral atomic.Int64 }

func (c *counted) Progressed(uint64, *driverv1alpha1.Applied)   { c.progress.Add(1) }
func (c *counted) Ended(*driverv1alpha1.ActionEnd)              { c.ends.Add(1) }
func (c *counted) WentNeutral()                                 { c.neutral.Add(1) }
func (c *counted) Observed(*driverv1alpha1.DriverEvent, uint64) { c.events.Add(1) }

// counting answers a link in a bubble, whose clock a busy machine does not hurry.
func counting(t *testing.T, kind string) (*driver.Link, *counted, *guest) {
	t.Helper()
	c := &counted{}
	link, g := pipedTo(t, kind, c)
	return link, c, g
}

// releases gives the slots back again and again until the link ends.
func releases(link *driver.Link, slots ...uint32) {
	for {
		for _, slot := range slots {
			link.Release(slot)
		}
		select {
		case <-time.After(100 * time.Microsecond):
		case <-link.Done():
			return
		}
	}
}

func state(sequence uint64) *driverv1alpha1.DriverMessage {
	return says(&driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Keyboard{Keyboard: &keyboardv1alpha1.State{}}})
}

func TestLink_AGuestSaysABoundedAmountInASecond(t *testing.T) {
	t.Parallel()
	const during = 1500 * time.Millisecond
	// The burst, and what comes in the time.
	const most = 400 + 600 + 1

	t.Run("states and neutrals", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			link, c, g := counting(t, keyboard)
			go func() {
				for n := uint64(1); g.actions.Send(state(n)) == nil && g.actions.Send(says(&driverv1alpha1.WentNeutral{Epoch: 1})) == nil; n++ {
				}
			}()
			time.Sleep(during)
			n := c.events.Load()
			assert.LessOrEqual(t, n, int64(most))
			assert.Greater(t, n, int64(400), "it is read on")
			assert.EqualValues(t, 1, c.neutral.Load(), "said once for an epoch")
			require.NoError(t, link.Err())
		})
	})
	t.Run("progress", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			link, c, g := counting(t, keyboard)
			require.NoError(t, link.Perform(numbered(1, action(keyboard)), time.Minute))
			go func() {
				for g.actions.Send(says(&driverv1alpha1.ActionProgress{Id: 1})) == nil {
				}
			}()
			time.Sleep(during)
			assert.LessOrEqual(t, c.progress.Load(), int64(most))
			require.NoError(t, link.Err())
		})
	})
	t.Run("bytes", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			link, c, g := counting(t, computerapi.CapabilitySpeaker)
			require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{}}))
			go func() {
				for n := uint64(1); ; n++ {
					s := &speakerv1alpha1.Sound{Position: n, Samples: make([]byte, 512<<10)}
					if g.actions.Send(says(&driverv1alpha1.DriverEvent{Sequence: n, Event: &driverv1alpha1.DriverEvent_Sound{Sound: s}})) != nil {
						return
					}
				}
			}()
			time.Sleep(during)
			// 4 MiB at once and 4 a second are 20 pieces of half a MiB, and one goes below zero.
			assert.LessOrEqual(t, c.events.Load(), int64(23))
			assert.Greater(t, c.events.Load(), int64(8))
			require.NoError(t, link.Err())
		})
	})
	t.Run("frames", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			link, c, g := counting(t, monitor)
			require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
			g.listen()
			e := frame(nil)
			show := func(slot uint32) {
				e.GetFrame().GetSlot().Slot = slot
				_ = g.actions.Send(says(e))
				e.Sequence++
			}
			for slot := range uint32(3) {
				show(slot)
			}
			// The Listener gives back what it was shown.
			go releases(link, 0, 1, 2)
			returned := 0
			for late := time.After(during); ; {
				select {
				case m := <-g.heard:
					if r := m.GetReleaseSlot(); r != nil {
						returned++
						show(r.GetSlot())
					}
					continue
				case <-late:
				}
				break
			}
			assert.LessOrEqual(t, returned, 91, "60 a second")
			assert.Greater(t, returned, 45)
			assert.LessOrEqual(t, c.events.Load(), int64(94))
			require.NoError(t, link.Err())
		})
	})
	t.Run("the bytes of frames", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			link, c, g := counting(t, monitor)
			require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{}}))
			g.listen()
			go releases(link, 2)
			go func() {
				e := stuffed(frame(nil), 1<<20-1000)
				for g.actions.Send(says(e)) == nil {
					e.Sequence++
					for m := range g.heard {
						if m.GetReleaseSlot() != nil {
							break
						}
					}
				}
			}()
			time.Sleep(during)
			assert.LessOrEqual(t, c.events.Load(), int64(12))
			assert.Greater(t, c.events.Load(), int64(5))
			require.NoError(t, link.Err())
		})
	})
}

func TestLink_AnActionDidNoMoreThanWasAsked(t *testing.T) {
	typed := func(n uint32) *driverv1alpha1.Applied {
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Keyboard{Keyboard: &keyboardv1alpha1.Applied{TextBytes: n}}}
	}
	link, l, g := opened(t, keyboard)
	text := &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: "né"}}}
	require.NoError(t, link.Perform(&driverv1alpha1.Perform{Id: 1, Action: &driverv1alpha1.Perform_Keyboard{Keyboard: text}}, time.Minute))
	g.say(says(&driverv1alpha1.ActionProgress{Id: 1, Applied: typed(3)}))
	next[*driverv1alpha1.ActionProgress](t, l)
	g.say(says(&driverv1alpha1.ActionProgress{Id: 1, Applied: typed(4)}))
	require.ErrorContains(t, ended(t, link), "entered 4 bytes of a text of 3")

	heard := func(n uint64) *driverv1alpha1.Applied {
		return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Microphone{Microphone: &microphonev1alpha1.Applied{Heard: n}}}
	}
	link, l, g = opened(t, computerapi.CapabilityMicrophone)
	speak := &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: 48000, Channels: 2}}}}
	require.NoError(t, link.Perform(&driverv1alpha1.Perform{Id: 1, Action: &driverv1alpha1.Perform_Microphone{Microphone: speak}}, time.Minute))
	require.NoError(t, link.Sound(1, &microphonev1alpha1.Sound{Samples: make([]byte, 40)}))
	require.NoError(t, link.Sound(1, &microphonev1alpha1.Sound{Position: 10, Samples: make([]byte, 40)}))
	g.say(says(&driverv1alpha1.ActionProgress{Id: 1, Applied: heard(20)}))
	next[*driverv1alpha1.ActionProgress](t, l)
	g.say(says(&driverv1alpha1.ActionProgress{Id: 1, Applied: heard(21)}))
	require.ErrorContains(t, ended(t, link), "21 samples were heard of 20")
}

// A client that moves the pointer fast is told of each move.
func TestLink_WhatTheHostAskedForIsNotReadLate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		link, c, g := counting(t, keyboard)
		start := time.Now()
		for id := uint64(1); id <= 3000; id++ {
			require.NoError(t, link.Perform(numbered(id, action(keyboard)), time.Minute))
			m := &driverv1alpha1.HostMessage{}
			for m.GetPerform() == nil {
				_, err := g.actions.Receive(m)
				require.NoError(t, err)
			}
			g.say(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_DONE}))
			g.say(state(id))
		}
		require.Eventually(t, func() bool { return c.events.Load() == 3000 }, slow, time.Millisecond)
		assert.EqualValues(t, 3000, c.ends.Load())
		assert.Less(t, time.Since(start), 5*time.Second, "at 400 a second it is 6.5 s")
	})
}

func TestLink_AStopDoesNotWaitForWhatIsReadLate(t *testing.T) {
	t.Parallel()
	tree := &elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Name: string(make([]byte, 1<<20-100))}}}
	for _, c := range []struct {
		name, kind string
		says       func(sequence uint64) *driverv1alpha1.DriverMessage
		// second is how many are taken in one.
		second float64
	}{
		{"many", keyboard, state, 400},
		// Each has the link wait a quarter of a second.
		{"long", computerapi.CapabilityElements, func(sequence uint64) *driverv1alpha1.DriverMessage {
			return says(&driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Tree{Tree: tree}})
		}, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				link, got, g := counting(t, c.kind)
				if c.kind != keyboard {
					require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
				}
				var latest atomic.Uint64
				go func() {
					for n := uint64(1); g.actions.Send(c.says(n)) == nil; n++ {
						// The end of the action a stop cancelled comes behind all that was said before it.
						if id := latest.Swap(0); id != 0 && g.actions.Send(says(&driverv1alpha1.ActionEnd{Id: id, Outcome: driverv1alpha1.Outcome_OUTCOME_CANCELLED})) != nil {
							return
						}
					}
				}()
				time.Sleep(1200 * time.Millisecond) // The burst is used up.
				before, start := got.events.Load(), time.Now()
				var longest time.Duration
				for id := uint64(1); id <= 20; id++ {
					require.NoError(t, link.Perform(numbered(id, action(c.kind)), time.Minute))
					go func() {
						epoch := g.asked()
						latest.Store(id)
						_ = g.stop.Send(&driverv1alpha1.StopAnswer{Epoch: epoch})
					}()
					time.Sleep(20 * time.Millisecond) // The link waits by then, before it takes more.
					at := time.Now()
					require.NoError(t, link.Stop())
					longest = max(longest, time.Since(at))
				}
				assert.Zero(t, longest)
				assert.EqualValues(t, 20, got.ends.Load())
				// Each of the 20 ends lets one more come, and each stop tells the latest state it left out.
				most := int64(c.second*time.Since(start).Seconds()) + 20 + 20 + 3
				assert.LessOrEqual(t, got.events.Load()-before, most, "a stop lets nothing else through")
			})
		})
	}
}

// It writes and reads in turns, as a driver of one thread, and says twice what is taken.
func TestLink_ADriverThatIsReadLateGoesOn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		link, c, g := counting(t, computerapi.CapabilityElements)
		require.NoError(t, link.Watch(&driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{}}))
		link.Hold(true)
		g.listen()
		tree := &elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Name: string(make([]byte, 900_000))}}}
		silent, heard := time.Duration(0), time.Now()
		start := time.Now()
		for n := uint64(1); time.Since(start) < 6*time.Second; n++ {
			g.say(says(&driverv1alpha1.DriverEvent{Sequence: n, Event: &driverv1alpha1.DriverEvent_Tree{Tree: tree}}))
			for more := true; more; {
				select {
				case m := <-g.heard:
					require.NotNil(t, m, "the connection ended")
					silent, heard = max(silent, time.Since(heard)), time.Now()
				default:
					more = false
				}
			}
		}
		require.NoError(t, link.Err())
		assert.Greater(t, c.events.Load(), int64(20))
		assert.Less(t, silent, 500*time.Millisecond, "its max_silence")
		g.stops()
		require.NoError(t, link.Stop())
	})
}

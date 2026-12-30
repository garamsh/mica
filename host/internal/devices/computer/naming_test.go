package computer_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// ended says that an action was done.
func (k *taken) ended(device string, e *driverv1alpha1.ActionEnd) {
	k.t.Helper()
	e.Outcome = driverv1alpha1.Outcome_OUTCOME_DONE
	k.say(&readerapi.End{Device: device, End: raw(k.t, e)})
}

// asksForNoPicture waits longer than mica-node does before it asks for the picture there is again.
func (k *taken) asksForNoPicture() {
	k.t.Helper()
	time.Sleep(200 * time.Millisecond)
	for len(k.got) > 0 {
		g := <-k.got
		require.Nil(k.t, g.m.GetSendPicture())
		require.Nil(k.t, g.m.GetEncode())
	}
}

// A screen may show what an action does before the driver says that it ended, and change no more. The
// picture there is then comes again, or no frame would ever name the action.
func TestWatch_AFrameNamesAnActionWhosePictureCameBeforeItsEnd(t *testing.T) {
	for _, way := range []struct {
		name    string
		options devices.MonitorOptions
		// begins answers how a picture is shown to the watch, and again waits until it is asked for once more.
		begins func(k *taken) (shows func(sequence uint64), again func())
	}{
		{"pool", options(1), func(k *taken) (func(uint64), func()) {
			o, _ := asked[*readerapi.ToReader_OpenPool](k)
			id := o.OpenPool.GetPool()
			k.say(&readerapi.PoolOpened{Pool: id}, sealed(k.t, poolBytes, allSeals))
			return func(uint64) { k.say(&readerapi.PoolFrame{Pool: id, Slot: 1}) }, func() {
				m, _ := asked[*readerapi.ToReader_SendPicture](k)
				assert.Equal(k.t, id, m.SendPicture.GetPool())
			}
		}},
		{"H.264", inH264(), func(k *taken) (func(uint64), func()) {
			asked[*readerapi.ToReader_Encode](k)
			return func(sequence uint64) { k.encoded(sequence, sequence == 1, "picture") }, func() {
				m, _ := asked[*readerapi.ToReader_Encode](k)
				assert.True(k.t, m.Encode.GetOn() && m.Encode.GetAgain())
			}
		}},
	} {
		t.Run(way.name, func(t *testing.T) {
			x, k := started(t, monitor, keyboard)
			var w devices.MonitorWatch
			settled(t, func() (err error) { w, err = x.WatchMonitor(way.options, x.frame); return err })
			shown := func() devices.Frame {
				t.Helper()
				f := next[devices.Frame](x.told)
				if slot := f.Message.GetSlot(); slot != nil {
					w.Release(slot.GetPool(), slot.GetSlot())
				}
				return f
			}
			shows, again := way.begins(k)
			k.pictured(1, 256)
			shows(1)
			assert.Empty(t, shown().After)

			// Nothing came since it was begun: what it does is to come, and nobody asks for more.
			require.NoError(t, x.Perform(press(1)))
			k.ended(keyboard, &driverv1alpha1.ActionEnd{Id: 1})
			next[devices.End](x.told)
			k.asksForNoPicture()

			require.NoError(t, x.Perform(press(2)))
			k.pictured(2, 256)
			shows(2)
			assert.Equal(t, []uint64{1}, shown().After)
			k.ended(keyboard, &driverv1alpha1.ActionEnd{Id: 2})
			again()
			shows(2)
			f := shown()
			assert.Equal(t, []uint64{2}, f.After)
			assert.Empty(t, f.Message.GetDamage())

			// Two at once are named by one.
			require.NoError(t, x.Perform(press(3)))
			require.NoError(t, x.Perform(press(4)))
			k.pictured(3, 256)
			shows(3)
			assert.Empty(t, shown().After)
			k.ended(keyboard, &driverv1alpha1.ActionEnd{Id: 3})
			k.ended(keyboard, &driverv1alpha1.ActionEnd{Id: 4})
			again()
			shows(3)
			assert.Equal(t, []uint64{3, 4}, shown().After)
			k.asksForNoPicture()

			// A picture that comes right after the end names it.
			require.NoError(t, x.Perform(press(5)))
			k.pictured(4, 256)
			shows(4)
			shown()
			k.ended(keyboard, &driverv1alpha1.ActionEnd{Id: 5})
			k.pictured(5, 256)
			shows(5)
			assert.Equal(t, []uint64{5}, shown().After)
			k.asksForNoPicture()
			assert.Empty(t, x.ch)
		})
	}
}

// What was asked for before the screen had another size may come after: it shows the screen before.
func TestWatch_IsGivenNoPictureOfTheScreenBefore(t *testing.T) {
	x, k := started(t, monitor)
	settled(t, func() error { _, err := x.WatchMonitor(options(1), x.frame); return err })
	o, _ := asked[*readerapi.ToReader_OpenPool](k)
	id := o.OpenPool.GetPool()
	k.say(&readerapi.PoolOpened{Pool: id}, sealed(t, poolBytes, allSeals))
	k.pictured(1, 256)
	k.say(&readerapi.PoolFrame{Pool: id, Slot: 0})
	next[devices.Frame](x.told)

	require.NoError(t, x.Perform(resize(1, 128, 64)))
	k.ended(monitor, &driverv1alpha1.ActionEnd{Id: 1, Applied: &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: &monitorv1alpha1.Size{Width: 128, Height: 64}}}}})
	k.say(&readerapi.PoolFrame{Pool: id, Slot: 1})
	r, _ := asked[*readerapi.ToReader_ReleaseSlots](k)
	assert.Equal(t, []uint32{1}, r.ReleaseSlots.GetSlots(), "it is written again")
	k.pictured(2, 128)
	k.say(&readerapi.PoolFrame{Pool: id, Slot: 1})
	f := next[devices.Frame](x.told)
	assert.EqualValues(t, 128, f.Message.GetSize().GetWidth())
	assert.EqualValues(t, 1, f.Message.GetSlot().GetSlot())
}

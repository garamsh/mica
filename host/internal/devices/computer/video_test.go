package computer_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const h264 = monitorv1alpha1.Format_FORMAT_H264

func inH264() devices.MonitorOptions {
	return devices.MonitorOptions{Formats: []monitorv1alpha1.Format{h264, monitorv1alpha1.Format_FORMAT_XRGB8888}, Caller: "alice", Session: "1"}
}

// alone says whether a picture is one that is read without those before it, by its first unit.
func alone(f devices.Frame) bool {
	return bytes.HasPrefix(f.Message.GetData(), []byte{0, 0, 0, 1, 0x67})
}

func TestComputer_TheScreenInH264(t *testing.T) {
	each(t, []string{monitor, keyboard}, func(t *testing.T, x *fixture) {
		w, err := x.WatchMonitor(inH264(), x.frame)
		require.NoError(t, err)
		assert.Equal(t, h264, w.Format())
		first := next[devices.Frame](x.told)
		assert.Nil(t, first.Pool)
		assert.True(t, first.Message.GetWhole() && alone(first))
		assert.Equal(t, h264, first.Message.GetFormat())
		_, err = w.SetReaders(1)
		require.Error(t, err)

		require.NoError(t, x.Perform(press(1)))
		next[devices.End](x.told)
		x.guest.Fake(monitor).Change()
		second := next[devices.Frame](x.told)
		assert.False(t, second.Message.GetWhole() || alone(second))
		assert.Greater(t, second.Picture, first.Picture)
		assert.Equal(t, []uint64{1}, second.After)
		assert.NotEmpty(t, second.Message.GetDamage())
		assert.Less(t, len(second.Message.GetData()), len(first.Message.GetData()))

		// Another watch begins with a whole one, which every watch gets.
		others := &told{t: t, ch: make(chan any, 100)}
		other, err := x.WatchMonitor(inH264(), others.frame)
		require.NoError(t, err)
		third := next[devices.Frame](others)
		assert.True(t, third.Message.GetWhole() && alone(third))
		assert.Equal(t, third.Message.GetData(), next[devices.Frame](x.told).Message.GetData())
		other.Close()

		w.Whole()
		assert.True(t, next[devices.Frame](x.told).Message.GetWhole(), "nothing changed, and it is made all the same")

		// The one of the new size is whole, and none of the old one follows it.
		require.NoError(t, x.Perform(resize(2, 100, 80)))
		next[resized](x.told)
		smaller := next[devices.Frame](x.told)
		assert.Equal(t, uint32(100), smaller.Message.GetSize().GetWidth())
		assert.True(t, smaller.Message.GetWhole() && alone(smaller))

		x.guest.Fake(monitor).Close()
		next[down](x.told)
		next[up](x.told)
		assert.True(t, next[devices.Frame](x.told).Message.GetWhole())
		w.Close()
		x.guest.Fake(monitor).Change()
		time.Sleep(100 * time.Millisecond)
		assert.Empty(t, x.ch)
		_, err = x.WatchMonitor(inH264(), x.frame)
		require.NoError(t, err)
		assert.True(t, next[devices.Frame](x.told).Message.GetWhole())
	})
}

func TestComputer_MakesWholePicturesForSlowClientsOnceASecond(t *testing.T) {
	x := awake(t, devicestest.Start(t), monitor)
	x.wait(monitor)
	w, err := x.WatchMonitor(inH264(), x.frame)
	require.NoError(t, err)
	next[devices.Frame](x.told)
	began, wholes := time.Now(), 0
	for time.Since(began) < 2500*time.Millisecond {
		w.Behind()
		x.guest.Fake(monitor).Change()
		time.Sleep(10 * time.Millisecond)
	}
	for len(x.ch) > 0 {
		if f := (<-x.ch).(devices.Frame); f.Message.GetWhole() {
			wholes++
		}
	}
	assert.Equal(t, 2, wholes)
}

// pictured says that the guest's screen shows a picture of a width.
func (k *taken) pictured(sequence uint64, width uint32) {
	k.t.Helper()
	k.say(&readerapi.Event{Device: monitor, Event: raw(k.t, &driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Frame{Frame: &monitorv1alpha1.Frame{
		Size: &monitorv1alpha1.Size{Width: width, Height: 64}, Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: width * 4, Whole: true,
		Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: 1, Length: uint64(width) * 64 * 4}},
	}}})})
}

// encoded sends a picture in H.264, in two pieces.
func (k *taken) encoded(sequence uint64, whole bool, data string) {
	k.t.Helper()
	k.say(&readerapi.Encoded{Sequence: sequence, Whole: whole, Data: []byte(data[:1]), More: true})
	k.say(&readerapi.Encoded{Sequence: sequence, Whole: whole, Data: []byte(data[1:])})
}

// A watch is given what follows on what it has, and nothing of a screen that is there no more.
func TestVideo_GivesWhatCanBeRead(t *testing.T) {
	x, k := started(t, monitor)
	w, err := x.WatchMonitor(inH264(), x.frame)
	require.NoError(t, err)
	encode, _ := asked[*readerapi.ToReader_Encode](k)
	assert.True(t, encode.Encode.GetOn())
	shown := func(want string) {
		t.Helper()
		assert.Equal(t, want, string(next[devices.Frame](x.told).Message.GetData()))
	}
	k.pictured(1, 256)
	k.encoded(1, false, "nothing before it")
	k.encoded(1, true, "whole")
	shown("whole")
	k.pictured(2, 256)
	k.encoded(2, false, "next")
	shown("next")
	k.encoded(1, true, "earlier")
	k.encoded(7, true, "never told of")
	k.pictured(3, 128)
	k.encoded(2, true, "the screen before")
	k.encoded(3, false, "nothing before it")
	k.encoded(3, true, "smaller")
	shown("smaller")
	w.Close()
	encode, _ = asked[*readerapi.ToReader_Encode](k)
	assert.False(t, encode.Encode.GetOn())
	assert.Empty(t, x.ch)
}

// The computer may close first: what a watch is asked after that, or was before, does nothing.
func TestComputer_AWatchOutlivesTheComputer(t *testing.T) {
	x, _ := started(t, monitor, elements)
	w, err := x.WatchMonitor(inH264(), x.frame)
	require.NoError(t, err)
	el, err := x.WatchElements(x.tree)
	require.NoError(t, err)
	w.Behind()
	x.Close()
	time.Sleep(1100 * time.Millisecond) // What Behind left for a second later.
	w.Behind()
	w.Whole()
	w.Close()
	el.Whole()
	el.Close()
}

package session

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

var (
	heard  = &speakerv1alpha1.Format{Rate: 48000, Channels: 2}
	spoken = &microphonev1alpha1.Format{Rate: 48000, Channels: 2}
)

// drivenSounds is the one watch of the speaker.
type drivenSounds struct {
	tell   func(*speakerv1alpha1.Sound)
	closed bool
}

func (d *driven) WatchSpeaker(f *speakerv1alpha1.Format, tell func(*speakerv1alpha1.Sound)) (devices.Watch, error) {
	if !proto.Equal(f, heard) {
		return nil, devices.ErrFormat
	}
	d.sounds = &drivenSounds{tell: tell}
	return d.sounds, nil
}

func (w *drivenSounds) Whole() {}
func (w *drivenSounds) Close() { w.closed = true }

func (d *driven) Sound(id uint64, s *microphonev1alpha1.Sound) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy {
		return devices.ErrBusy
	}
	if len(d.given) == 0 || d.given[len(d.given)-1].ID != id {
		return errors.New("a sound of no Speak")
	}
	d.spoken = append(d.spoken, s)
	return nil
}

func listens() *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: speaker, Role: roleAgent, Mode: computerv1alpha1.Mode_MODE_WATCH, Ttl: durationpb.New(time.Minute),
		Watch: &computerv1alpha1.Acquire_Speaker{Speaker: &speakerv1alpha1.Watch{Format: proto.CloneOf(heard)}},
	}}}
}

func TestAWatchOfTheSpeaker(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.must(listens()).GetAcquired().GetLease()
		m, w := agent.media(), d.sounds
		position := func() uint64 {
			for {
				if s := m.receive().GetEvent(); s.GetSound() != nil {
					assert.Equal(t, []any{speaker, uint64(0)}, []any{s.GetHeader().GetSource(), s.GetObservation()})
					return s.GetSound().GetPosition()
				}
			}
		}
		// Each piece comes, in order, and through a new generation.
		for n := range uint64(3) {
			w.tell(&speakerv1alpha1.Sound{Position: n, Samples: make([]byte, 4)})
		}
		d.to.Down(keyboard)
		for n := range uint64(3) {
			assert.Equal(t, n, position())
		}

		// A client that is too slow is given the newest, and the position shows the gap.
		const piece = maxHeard / 4
		for n := range uint64(6) {
			w.tell(&speakerv1alpha1.Sound{Position: 100 + n, Samples: make([]byte, piece)})
		}
		assert.Equal(t, uint64(103), position())
		assert.Equal(t, uint64(104), position())
		assert.Equal(t, uint64(105), position())

		// What a piece takes beside its samples counts, so tiny pieces do not all wait.
		const tiny = 4 * maxHeard / pieceBytes
		for n := range uint64(tiny) {
			w.tell(&speakerv1alpha1.Sound{Position: 200 + n, Samples: make([]byte, 4)})
		}
		assert.Greater(t, position(), uint64(200+tiny-maxHeard/pieceBytes))

		d.to.Down(speaker)
		agent.must(halt(sessionScope, 0))
		agent.must(release(lease))
		assert.True(t, w.closed)
		w.tell(&speakerv1alpha1.Sound{Samples: make([]byte, 4)}) // It was on its way.
		for _, e := range agent.events {
			assert.NotEqual(t, speaker, e.GetDeviceNeutral().GetCapability(), "it holds nothing")
		}
	})
}

func speaking48k() *microphonev1alpha1.Action {
	return &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: proto.CloneOf(spoken)}}}
}

// says gives a Speak a piece of that many samples in each channel.
func (m media) says(key string, epoch, position uint64, samples int, last bool) {
	m.m.Handle(&computerv1alpha1.MediaRequest{Id: 9, Request: &computerv1alpha1.MediaRequest_MicrophoneSound{MicrophoneSound: &computerv1alpha1.MicrophoneSound{
		Action: key, Epoch: epoch, Sound: &microphonev1alpha1.Sound{Position: position, Samples: make([]byte, samples*4), Last: last},
	}}})
}

func TestASpeak(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(microphone)
		m := agent.media()
		wrong := speaking48k()
		wrong.GetSpeak().Format.Rate = 1
		agent.refused(reasonUnsupported, agent.act(lease, "k", wrong))
		agent.refused(reasonInvalid, agent.act(lease, "k", &microphonev1alpha1.Action{}))
		ahead := int(agent.s.c.Description("c", nil, false).GetCapabilities()[6].GetMicrophone().GetMaxAhead())
		assert.Equal(t, maxAhead/4, ahead, "what a driver offers beyond that is not kept here")

		// What comes before the device has the Speak waits for it.
		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(lease, "k", speaking48k()))
		m.says("k", 1, 0, 10, false)
		assert.Empty(t, d.spoken)
		d.set(func() { d.refuse, d.busy = nil, true })
		time.Sleep(pumpAgain)
		synctest.Wait()
		m.says("k", 1, 10, 10, false)
		assert.Empty(t, d.spoken)
		d.set(func() { d.busy = false })
		time.Sleep(pumpAgain)
		synctest.Wait()
		assert.Len(t, d.spoken, 1, "what waits is joined")

		m.says("k", 1, 25, 10, false)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason(), "a gap")
		m.says("other", 1, 0, 1, false)
		assert.Equal(t, reasonGone, m.refusal().GetReason())
		m.says("k", 1, 20, ahead-19, false)
		assert.Equal(t, reasonBusy, m.refusal().GetReason(), "one sample too far ahead")
		m.says("k", 1, 20, ahead-20, false)
		total := 0
		for _, s := range d.spoken {
			assert.Equal(t, uint64(total), s.GetPosition())
			assert.LessOrEqual(t, len(s.GetSamples()), spokenPiece)
			total += len(s.GetSamples()) / 4
		}
		assert.Equal(t, ahead, total)

		// What was heard makes room, and no more than was sent.
		heard := func(n uint64) *driverv1alpha1.Applied {
			return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Microphone{Microphone: &microphonev1alpha1.Applied{Heard: n}}}
		}
		id := d.given[0].ID
		d.to.Progressed(id, heard(5))
		m.says("k", 1, uint64(ahead), 6, false)
		assert.Equal(t, reasonBusy, m.refusal().GetReason())
		m.says("k", 1, uint64(ahead), 5, false)
		d.to.Progressed(id, heard(1<<40))
		m.says("k", 1, uint64(ahead)+5, ahead+1, false)
		assert.Equal(t, reasonBusy, m.refusal().GetReason(), "nobody hears what was not sent")
		m.says("k", 1, uint64(ahead)+5, 0, true)
		assert.True(t, d.spoken[len(d.spoken)-1].GetLast())
		m.says("k", 1, uint64(ahead)+5, 1, false)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason(), "the last came")
		d.end(heard(uint64(ahead) + 5))
		end := agent.next(func(e *computerv1alpha1.ControlEvent) bool { return e.GetActionEnd() != nil })
		assert.Equal(t, uint64(ahead)+5, end.GetActionEnd().GetApplied().GetMicrophone().GetHeard())
		m.says("k", 1, uint64(ahead)+5, 1, false)
		assert.Equal(t, reasonGone, m.refusal().GetReason())

		agent.must(agent.act(lease, "halted", speaking48k()))
		agent.must(halt(sessionScope, 0))
		m.says("halted", 1, 0, 1, false)
		assert.Equal(t, reasonHalted, m.refusal().GetReason())
	})
}

// What waits of a Speak is kept in few pieces, however small those of the client.
func TestASpeakOfManyTinyPieces(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(microphone)
		m := agent.media()
		d.set(func() { d.busy = true })
		agent.must(agent.act(lease, "k", speaking48k()))
		const pieces = 1000
		for n := range uint64(pieces) {
			m.says("k", 1, n, 1, n == pieces-1)
		}
		d.set(func() { d.busy = false })
		time.Sleep(pumpAgain)
		synctest.Wait()
		require.Len(t, d.spoken, 1)
		assert.Equal(t, []any{uint64(0), 4 * pieces, true}, []any{d.spoken[0].GetPosition(), len(d.spoken[0].GetSamples()), d.spoken[0].GetLast()})
	})
}

// A piece that the devices refuse for another reason than being busy ends the Speak, as what follows
// would not fit it.
func TestASpeakWithAPieceThatIsRefused(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(microphone)
		m := agent.media()
		agent.must(agent.act(lease, "first", speaking48k()))
		agent.must(agent.act(lease, "second", speaking48k()))
		m.says("first", 1, 0, 1, false)
		assert.Equal(t, cancelled, agent.end("first"))
		assert.Nil(t, agent.s.acts["first"].speak, "its key is remembered, and not its sound")
	})
}

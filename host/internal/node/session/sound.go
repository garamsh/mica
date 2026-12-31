package session

import (
	"errors"
	"os"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	// sampleBytes is what a sample of one channel takes in every format.
	sampleBytes = 2
	// maxHeard bounds the sound that waits for a client: above two seconds of 48 kHz in two channels.
	// pieceBytes is what each piece of it counts beside its size, for what keeping it takes.
	maxHeard   = 512 << 10
	pieceBytes = 256
	// maxAhead bounds the sound of one Speak that waits, whatever the driver offers: above five seconds
	// of 48 kHz in two channels. spokenPiece is the most the driver is given at once.
	maxAhead    = 1 << 20
	spokenPiece = 256 << 10
)

// speakerWatch is a lease that listens to the speaker. c.mu guards it.
type speakerWatch struct {
	s      *Session
	l      *lease
	driven devices.Watch
	closed bool
	// waiting are the pieces the client was not given, in order, of that many bytes. The first go when
	// they are too many: the position of the next shows the gap.
	waiting []*speakerv1alpha1.Sound
	bytes   int
}

func (s *Session) watchSpeaker(l *lease, r *speakerv1alpha1.Watch) (watch, error) {
	w := &speakerWatch{s: s, l: l}
	driven, err := s.c.on.driven.WatchSpeaker(r.GetFormat(), w.heard)
	if err != nil {
		return nil, err
	}
	w.driven = driven
	return w, nil
}

func (w *speakerWatch) heard(sound *speakerv1alpha1.Sound) {
	c := w.s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed {
		return
	}
	w.waiting = append(w.waiting, sound)
	w.bytes += proto.Size(sound) + pieceBytes
	for w.bytes > maxHeard {
		w.take()
	}
	w.s.media.look()
}

func (w *speakerWatch) take() *speakerv1alpha1.Sound {
	sound := w.waiting[0]
	w.waiting[0] = nil
	w.waiting = w.waiting[1:]
	w.bytes -= proto.Size(sound) + pieceBytes
	return sound
}

func (w *speakerWatch) next(m *Media) (*computerv1alpha1.MediaMessage, *os.File) {
	if len(w.waiting) == 0 {
		return nil, nil
	}
	return m.observed(w.l, 0, nil, &computerv1alpha1.MediaEvent{Event: &computerv1alpha1.MediaEvent_Sound{Sound: w.take()}}), nil
}

// anew leaves the sound as it is: it goes on through a new generation, and a gap shows by itself.
func (w *speakerWatch) anew() {}

func (w *speakerWatch) close() {
	if w.closed {
		return
	}
	w.closed, w.waiting, w.bytes = true, nil, 0
	w.driven.Close()
}

// speaking is how far a Speak got (CC-22), in samples of one channel. Nothing of it is kept once it ended.
type speaking struct {
	channels uint64
	// ahead is how far received may be before heard.
	ahead, received, heard uint64
	last                   bool
	// waiting is what the device was not given yet, and retrying says that it is given more later.
	waiting  []*microphonev1alpha1.Sound
	retrying bool
}

// microphoneOffers describes the microphone, with what one Speak may have ahead here.
func microphoneOffers(m *microphonev1alpha1.Description) *microphonev1alpha1.Description {
	channels := uint32(1)
	for _, f := range m.GetFormats() {
		channels = max(channels, f.GetChannels())
	}
	return &microphonev1alpha1.Description{Formats: m.GetFormats(), MaxAhead: min(m.GetMaxAhead(), maxAhead/sampleBytes/uint64(channels))}
}

// checkMicrophone answers why the microphone does not do a, or nil.
func (c *Computer) checkMicrophone(a *microphonev1alpha1.Action) *computerv1alpha1.Refusal {
	offers := c.device(computerapi.CapabilityMicrophone).detail.GetMicrophone()
	switch {
	case a.GetSpeak() == nil:
		return invalidAct("the action is empty")
	case !slices.ContainsFunc(offers.GetFormats(), func(f *microphonev1alpha1.Format) bool { return proto.Equal(f, a.GetSpeak().GetFormat()) }):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such format")
	}
	return nil
}

// speak begins a Speak that was checked, and answers nil for another action.
func (c *Computer) speak(r *computerv1alpha1.Act) *speaking {
	f := r.GetMicrophone().GetSpeak().GetFormat()
	if f == nil {
		return nil
	}
	offers := microphoneOffers(c.device(computerapi.CapabilityMicrophone).detail.GetMicrophone())
	return &speaking{channels: uint64(f.GetChannels()), ahead: offers.GetMaxAhead()}
}

// speaks takes a piece of a Speak from the client.
func (m *Media) speaks(r *computerv1alpha1.MicrophoneSound) *computerv1alpha1.Refusal {
	s := m.s
	a := s.acts[r.GetAction()]
	if a == nil || a.speak == nil {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such Speak, or it ended")
	}
	if s.stops(a.lease, r.GetEpoch()) {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	}
	p, sound := a.speak, r.GetSound()
	frame := sampleBytes * int(p.channels)
	samples := uint64(len(sound.GetSamples()) / frame)
	switch {
	case p.last || sound.GetPosition() != p.received || len(sound.GetSamples())%frame != 0:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the piece does not follow the one before it")
	case p.received+samples > p.heard+p.ahead:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "the piece is too far ahead")
	}
	for data := range slices.Chunk(sound.GetSamples(), spokenPiece/frame*frame) {
		// Joined to the one before it where that has room: many tiny pieces are not kept apart.
		if n := len(p.waiting); n > 0 && len(p.waiting[n-1].Samples)+len(data) <= spokenPiece {
			p.waiting[n-1].Samples = append(p.waiting[n-1].Samples, data...)
		} else {
			p.waiting = append(p.waiting, &microphonev1alpha1.Sound{Position: p.received, Samples: data})
		}
		p.received += uint64(len(data) / frame)
	}
	if sound.GetLast() {
		p.last = true
		if len(sound.GetSamples()) == 0 {
			p.waiting = append(p.waiting, &microphonev1alpha1.Sound{Position: p.received})
		}
		p.waiting[len(p.waiting)-1].Last = true
	}
	s.c.feed(a)
	return nil
}

// feed gives the device what waits of a Speak that it has, as far as it takes it.
func (c *Computer) feed(a *action) {
	p := a.speak
	if p == nil || c.on == nil || a.id == 0 || c.on.acts[a.id] != a {
		return
	}
	for len(p.waiting) > 0 {
		err := c.on.driven.Sound(a.id, p.waiting[0])
		if errors.Is(err, devices.ErrBusy) {
			c.feedLater(a)
			return
		}
		if err != nil {
			c.log.Error("a piece of sound is not given to the microphone", "error", err)
			c.on.driven.Cancel(a.id)
			return
		}
		p.waiting[0] = nil
		p.waiting = p.waiting[1:]
	}
}

func (c *Computer) feedLater(a *action) {
	p := a.speak
	if p.retrying {
		return
	}
	p.retrying = true
	time.AfterFunc(pumpAgain, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		p.retrying = false
		c.feed(a)
	})
}

// hears notes how much of a Speak programs were given, which is the guest's word.
func (a *action) hears(applied *computerv1alpha1.Applied) {
	if m := applied.GetMicrophone(); a.speak != nil && m != nil {
		a.speak.heard = max(a.speak.heard, min(m.GetHeard(), a.speak.received))
	}
}

package computertest

import (
	"bytes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func mediaScenarios() []Scenario {
	return []Scenario{
		{Name: "WholeFrames", Part: PartSession, Covers: []string{"CC-33"}, Needs: needsMonitor, run: checkWholeFrames},
		{Name: "MediaAgain", Part: PartSession, Covers: []string{"CC-6"}, Needs: needsMonitor, run: checkMediaAgain},
		{Name: "FrameCause", Part: PartSession, Covers: []string{"CC-34"}, Needs: needsPointer, run: checkFrameCause},
		{Name: "NetworkFrames", Part: PartSession, Covers: []string{"CC-3"}, Needs: needsMonitor, Binding: wire.BindingWebSocket, run: checkNetworkFrames},
		{Name: "ManyWatch", Part: PartSession, Covers: []string{"CC-23"}, Needs: needsMonitor, run: checkManyWatch},
		{Name: "Speaker", Part: PartSession, Covers: []string{"CC-14"}, Needs: []string{computerapi.CapabilitySpeaker}, run: checkSpeaker},
	}
}

func checkWholeFrames(s *suite) {
	c := s.open(s.Agent)
	c.openMedia()
	c.acquire(computerapi.CapabilityMonitor, agent, watching)
	first := c.frame(0, 0)
	assert.True(s, first.GetFrame().GetWhole(), "the first frame is whole")
	size := first.GetFrame().GetSize()
	c.resize(size.GetWidth()-16, size.GetHeight()-16)
	next := c.frame(first.GetObservation(), first.GetHeader().GetGeneration()+1)
	assert.True(s, next.GetFrame().GetWhole(), "the first frame of a generation is whole")
	assert.Equal(s, size.GetWidth()-16, next.GetFrame().GetSize().GetWidth())
	c.resize(size.GetWidth(), size.GetHeight())
}

func checkMediaAgain(s *suite) {
	c := s.open(s.Agent)
	// No slot is given back, so frames come again only if the new connection counts them as given.
	c.openMedia().holds = true
	c.acquire(computerapi.CapabilityMonitor, agent, watching)
	first := c.frame(0, 0)
	c.openMedia()
	next := c.frame(0, 0)
	assert.True(s, next.GetFrame().GetWhole(), "a watch begins with a whole frame on a new connection")
	assert.Greater(s, next.GetObservation(), first.GetObservation())
	if slot := next.GetFrame().GetSlot(); slot != nil {
		assert.Equal(s, first.GetFrame().GetSlot().GetPool(), slot.GetPool(), "an open pool is given again")
		assert.NotEmpty(s, c.pixels(slot))
	}
}

func checkFrameCause(s *suite) {
	c := s.looks(s.Agent, agent)
	first := c.frame(0, 0)
	a := c.click(first.GetObservation())
	c.done(a)
	shown := c.frameShowing(a.GetKey(), first.GetObservation())
	assert.Greater(s, shown.GetObservation(), first.GetObservation())
}

func checkNetworkFrames(s *suite) {
	c := s.open(s.Agent)
	c.openMedia()
	got := c.acquire(computerapi.CapabilityMonitor, agent, watching)
	require.Equal(s, monitorv1alpha1.Format_FORMAT_H264.String(), got.GetFormat().String())
	f := c.frame(0, 0).GetFrame()
	assert.Equal(s, got.GetFormat(), f.GetFormat())
	// Annex B: a start code, then the sequence parameter set before the key frame.
	units := bytes.Split(f.GetData(), []byte{0, 0, 1})
	require.Greater(s, len(units), 2)
	kinds := map[byte]bool{}
	for _, unit := range units[1:] {
		if len(unit) > 0 {
			kinds[unit[0]&0x1f] = true
		}
	}
	assert.True(s, kinds[7] && kinds[8] && kinds[5], "a whole frame holds its parameter sets and a key frame")
	c.message("no pool over a network", 0, func(m *computerv1alpha1.MediaMessage) bool {
		assert.Nil(s, m.GetPoolOpened())
		return m.GetEvent() != nil
	})
}

func checkManyWatch(s *suite) {
	for _, cred := range []Credential{s.Agent, s.OtherAgent} {
		for range 2 {
			c := s.open(cred)
			c.openMedia()
			c.acquire(computerapi.CapabilityMonitor, agent, watching)
			c.frame(0, 0)
		}
	}
}

func checkSpeaker(s *suite) {
	formats := s.capability(computerapi.CapabilitySpeaker).GetSpeaker().GetFormats()
	c := s.open(s.Agent)
	c.openMedia()
	c.refused(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, acquire(computerapi.CapabilitySpeaker, agent, controlling))
	c.acquire(computerapi.CapabilitySpeaker, agent, watching, func(a *computerv1alpha1.Acquire) {
		a.Watch = &computerv1alpha1.Acquire_Speaker{Speaker: &speakerv1alpha1.Watch{Format: formats[0]}}
	})
	next, from := uint64(0), 0
	for range 5 {
		sound := c.message("sound", from, func(m *computerv1alpha1.MediaMessage) bool {
			from++
			return m.GetEvent().GetSound() != nil
		}).GetEvent().GetSound()
		assert.GreaterOrEqual(s, sound.GetPosition(), next, "a piece does not repeat the one before it")
		frame := 2 * int(formats[0].GetChannels())
		require.NotEmpty(s, sound.GetSamples())
		require.Zero(s, len(sound.GetSamples())%frame)
		next = sound.GetPosition() + uint64(len(sound.GetSamples())/frame)
	}
}

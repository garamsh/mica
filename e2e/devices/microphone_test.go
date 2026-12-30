//go:build devices_real

package devices

import (
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
)

const (
	microphone = computerapi.CapabilityMicrophone
	// ahead is the most samples the microphone takes before they are heard.
	ahead = rate
	// most is the most samples the sound server takes at a time.
	most = 1024
)

func TestTheMicrophonePassesTheSuite(t *testing.T) {
	t.Parallel()
	drivertest.Run(t, drivertest.Config{Kind: microphone, Dial: startSoundServer(t).drive(microphone).dial})
}

// recorder is a program that records from the microphone.
type recorder struct {
	t   *testing.T
	out io.Reader
}

// record starts a program that records, and answers when it gets sound.
func (s *soundServer) record() *recorder {
	s.t.Helper()
	p := exec.Command("pacat", "--record", "--raw", "--format=s16le", "--rate=48000", "--channels=1", "--latency-msec=10", "--device=mica-microphone")
	p.Env, p.Stderr = s.env, os.Stderr
	out, err := p.StdoutPipe()
	require.NoError(s.t, err)
	require.NoError(s.t, p.Start(), "the tests need pacat")
	s.t.Cleanup(func() {
		_ = p.Process.Kill()
		_ = p.Wait()
	})
	r := &recorder{t: s.t, out: out}
	require.Equal(s.t, make([]int16, 1), r.samples(1), "silence comes first")
	return r
}

func (r *recorder) samples(count int) []int16 {
	r.t.Helper()
	raw := make([]byte, 2*count)
	_, err := io.ReadFull(r.out, raw)
	require.NoError(r.t, err)
	got := make([]int16, count)
	for i := range got {
		got[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return got
}

// heard answers what is recorded in the time, without the silence before and after it.
func (r *recorder) heard(long time.Duration) []int16 {
	r.t.Helper()
	got := r.samples(int(long.Seconds() * rate))
	sound := func(s int16) bool { return s != 0 }
	first := slices.IndexFunc(got, sound)
	if first < 0 {
		return nil
	}
	last := len(got)
	for got[last-1] == 0 {
		last--
	}
	return got[first:last]
}

// numbered are samples that are 1 at first and then one more than the one before, none of them 0.
func numbered(from, count int) []int16 {
	samples := make([]int16, count)
	for i := range samples {
		samples[i] = int16((from+i)%30000 + 1)
	}
	return samples
}

func speaking() *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Microphone{Microphone: &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{
		Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: rate, Channels: 1}},
	}}}}
}

func (h *host) sound(id uint64, position int, samples []int16, last bool) {
	h.t.Helper()
	raw := make([]byte, 0, 2*len(samples))
	for _, s := range samples {
		raw = binary.LittleEndian.AppendUint16(raw, uint16(s))
	}
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_MicrophoneSound{MicrophoneSound: &driverv1alpha1.MicrophoneSound{
		Id: id, Sound: &microphonev1alpha1.Sound{Position: uint64(position), Samples: raw, Last: last},
	}}})
}

func heard(e *driverv1alpha1.ActionEnd) int {
	return int(e.GetApplied().GetMicrophone().GetHeard())
}

// begun waits until some of a Speak was heard.
func (h *host) begun(id uint64) {
	h.t.Helper()
	for {
		p := h.receive().GetActionProgress()
		if p.GetId() == id && p.GetApplied().GetMicrophone().GetHeard() > 0 {
			return
		}
	}
}

func (h *host) halt() {
	h.t.Helper()
	require.NoError(h.t, h.stop.Send(&driverv1alpha1.StopRequest{Epoch: 2}))
	_, err := h.stop.Receive(&driverv1alpha1.StopAnswer{})
	require.NoError(h.t, err)
}

func TestAProgramHearsWhatTheHostSaysAndOnce(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	h := s.drive(microphone).open(t, microphone)
	r := s.record()
	const count = 3*rate/2 + 7
	id := h.perform(speaking())
	all := numbered(0, count)
	const pace = rate / 50
	go func() {
		for at := 0; at < count; at += pace {
			end := min(at+pace, count)
			h.sound(id, at, all[at:end], end == count)
			time.Sleep(15 * time.Millisecond)
		}
	}()
	e := h.end(id)
	require.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE.String(), e.GetOutcome().String(), "%s", e.GetDetail())
	assert.Equal(t, count, heard(e))
	assert.Equal(t, all, r.heard(2*time.Second))
	assert.Empty(t, r.heard(time.Second), "silence follows")
}

func TestSoundThatComesLateIsHeardWhole(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	h := s.drive(microphone).open(t, microphone)
	r := s.record()
	const count, half = 4801, 2401
	id := h.perform(speaking())
	all := numbered(0, count)
	h.sound(id, 0, all[:half], false)
	time.Sleep(300 * time.Millisecond)
	h.sound(id, half, all[half:], true)
	assert.Equal(t, count, heard(h.end(id)))
	got := slices.DeleteFunc(r.heard(time.Second), func(s int16) bool { return s == 0 })
	assert.Equal(t, all, got)
}

func TestASpeakThatEndsEarlyLeavesSilenceAndNothingForTheNext(t *testing.T) {
	t.Parallel()
	const cancelled = driverv1alpha1.Outcome_OUTCOME_CANCELLED
	for name, c := range map[string]struct {
		over    func(h *host, id uint64)
		outcome driverv1alpha1.Outcome
	}{
		"a stop":              {func(h *host, _ uint64) { h.halt() }, cancelled},
		"the stop connection": {func(h *host, _ uint64) { require.NoError(h.t, h.stop.Close()) }, 0},
		"the host is gone":    {func(h *host, _ uint64) { require.NoError(h.t, h.actions.Close()) }, 0},
		"a cancel": {func(h *host, id uint64) {
			h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Cancel{Cancel: &driverv1alpha1.Cancel{Id: id}}})
		}, cancelled},
		"a piece in the wrong place": {func(h *host, id uint64) { h.sound(id, 5, numbered(0, 9), false) }, driverv1alpha1.Outcome_OUTCOME_FAILED},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSoundServer(t)
			d := s.drive(microphone)
			h := d.open(t, microphone)
			r := s.record()
			id := h.perform(speaking())
			h.sound(id, 0, numbered(0, ahead), false)
			h.begun(id)
			c.over(h, id)
			got := r.heard(ahead * time.Second / rate)
			assert.Equal(t, numbered(0, len(got)), got)
			assert.Less(t, len(got), ahead/4, "it is cut")
			if c.outcome != 0 {
				e := h.end(id)
				assert.Equal(t, c.outcome.String(), e.GetOutcome().String())
				assert.InDelta(t, len(got), heard(e), most, "the end says how much was heard")
			}
			_ = h.actions.Close()

			again := d.open(t, microphone)
			id = again.perform(speaking())
			next := numbered(20000, rate/5)
			again.sound(id, 0, next, true)
			assert.Equal(t, len(next), heard(again.end(id)))
			assert.Equal(t, next, r.heard(time.Second), "nothing of the one before is left")
		})
	}
}

func TestASilentHostLeavesSilence(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	d := s.drive(microphone)
	h := d.open(t, microphone)
	r := s.record()
	id := h.perform(speaking())
	h.sound(id, 0, numbered(0, ahead), false)
	got := r.heard(2 * time.Second)
	// What is less than the server takes at a time waits for more, which may still come.
	require.Greater(t, len(got), ahead-most)
	assert.Equal(t, numbered(0, len(got)), got)
	for h.receive().GetWentNeutral() == nil {
	}
	assert.Empty(t, r.heard(time.Second))
}

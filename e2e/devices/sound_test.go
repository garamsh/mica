//go:build devices_real

package devices

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	speaker = computerapi.CapabilitySpeaker
	// rate is the samples of one channel in a second.
	rate = 48000
	// frameBytes is one sample of each of the speaker's two channels.
	frameBytes = 4
)

// soundServer is a PipeWire of a test's own, with the sinks of testdata/sound.
type soundServer struct {
	t   *testing.T
	env []string
	// protocol is the program that serves the socket.
	protocol *exec.Cmd
}

func startSoundServer(t *testing.T) *soundServer {
	t.Helper()
	// A socket's path is at most 107 bytes, and a test's own directory may be longer.
	dir, err := os.MkdirTemp("", "snd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	config, err := filepath.Abs("testdata/sound")
	require.NoError(t, err)
	s := &soundServer{t: t, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "PIPEWIRE_RUNTIME_DIR=" + dir, "PULSE_RUNTIME_PATH=" + dir,
		"PULSE_SERVER=unix:" + filepath.Join(dir, "native"), "WIREPLUMBER_CONFIG_DIR=" + config,
	}}
	s.run("pipewire", "-c", filepath.Join(config, "pipewire.conf"))
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "pipewire-0")); return err == nil }, 10*time.Second, 5*time.Millisecond, "PipeWire listens")
	s.protocol = s.run("pipewire", "-c", filepath.Join(config, "pipewire-pulse.conf"))
	s.run("wireplumber")
	return s
}

// run starts a program of the sound server, which ends with the test.
func (s *soundServer) run(name string, args ...string) *exec.Cmd {
	s.t.Helper()
	p := exec.Command(name, args...)
	p.Env, p.Stderr = s.env, os.Stderr
	require.NoError(s.t, p.Start(), "the tests need PipeWire and WirePlumber")
	s.t.Cleanup(func() {
		_ = p.Process.Signal(syscall.SIGTERM)
		_ = p.Wait()
	})
	return p
}

func (s *soundServer) drive(kind string) *driver {
	s.t.Helper()
	return drive(s.t, kind, s.env...)
}

// play has a program play as many frames: the first is 1, each is one more than the one before, and
// silence is 0.
func (s *soundServer) play(frames int) {
	s.t.Helper()
	p := exec.Command("pacat", "--playback", "--raw", "--format=s16le", "--rate=48000", "--channels=2", "--device=mica-speaker")
	p.Env, p.Stderr = s.env, os.Stderr
	in, err := p.StdinPipe()
	require.NoError(s.t, err)
	require.NoError(s.t, p.Start(), "the tests need pacat")
	s.t.Cleanup(func() {
		_ = p.Process.Kill()
		_ = p.Wait()
	})
	samples := make([]byte, 0, frames*frameBytes)
	for n := range frames {
		samples = binary.LittleEndian.AppendUint32(samples, uint32(n+1))
	}
	go func() {
		_, _ = in.Write(samples)
		_ = in.Close()
	}()
}

func TestTheSpeakerPassesTheSuite(t *testing.T) {
	t.Parallel()
	drivertest.Run(t, drivertest.Config{Kind: speaker, Dial: startSoundServer(t).drive(speaker).dial})
}

func (h *host) watchSpeaker(on bool) {
	h.t.Helper()
	w := &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{Format: &speakerv1alpha1.Format{Rate: rate, Channels: 2}}}}
	if !on {
		w.Watch = &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}
	}
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: w}})
}

// piece is a piece of sound as its host gets it.
type piece struct {
	position uint64
	frames   []uint32
}

func (p piece) end() uint64 { return p.position + uint64(len(p.frames)) }

func (h *host) piece() piece {
	h.t.Helper()
	sound := h.receive().GetEvent().GetSound()
	require.NotNil(h.t, sound)
	require.Zero(h.t, len(sound.GetSamples())%frameBytes)
	p := piece{position: sound.GetPosition()}
	for s := sound.GetSamples(); len(s) > 0; s = s[frameBytes:] {
		p.frames = append(p.frames, binary.LittleEndian.Uint32(s))
	}
	return p
}

// until answers the pieces up to the one that has the frame.
func (h *host) until(frame uint32) []piece {
	h.t.Helper()
	var all []piece
	for {
		p := h.piece()
		all = append(all, p)
		for _, f := range p.frames {
			if f == frame {
				return all
			}
		}
	}
}

func TestTheHostGetsWhatAProgramPlays(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	h := s.drive(speaker).open(t, speaker)
	h.watchSpeaker(true)
	require.Zero(t, h.piece().position)
	const count = rate
	s.play(count)
	var got []uint32
	next := uint64(0)
	for _, p := range h.until(count) {
		if next > 0 {
			assert.Equal(t, next, p.position, "no gap and nothing twice")
		}
		next = p.end()
		for _, f := range p.frames {
			if f != 0 || len(got) > 0 && got[len(got)-1] != count {
				got = append(got, f)
			}
		}
	}
	want := make([]uint32, count)
	for n := range want {
		want[n] = uint32(n + 1)
	}
	assert.Equal(t, want, got)
}

func TestWhatAHostMissesOfTheSoundShowsAsAGap(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	h := s.drive(speaker).open(t, speaker)
	h.watchSpeaker(true)
	const count = 6 * rate
	s.play(count)
	h.until(rate / 10)
	time.Sleep(4 * time.Second)
	pieces := h.until(count)
	missed := uint64(0)
	for i, p := range pieces {
		if i > 0 {
			require.GreaterOrEqual(t, p.position, pieces[i-1].end())
			missed += p.position - pieces[i-1].end()
		}
	}
	assert.Greater(t, missed, uint64(rate), "more than what is kept went by")
	// Every frame is at the position it was played at, so the last one is as far from the first as it was
	// then.
	last := pieces[len(pieces)-1]
	for _, p := range pieces {
		for i, f := range p.frames {
			if f != 0 {
				at := p.position + uint64(i)
				require.Equal(t, last.position-uint64(last.frames[0]), at-uint64(f))
			}
		}
	}
}

func TestAWatchBeginsWithWhatIsPlayedThen(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	h := s.drive(speaker).open(t, speaker)
	h.watchSpeaker(true)
	s.play(10 * rate)
	before := h.until(rate / 2)
	h.watchSpeaker(false)
	const pause = time.Second
	time.Sleep(pause)
	h.watchSpeaker(true)
	p := h.piece()
	for p.position != 0 {
		before = append(before, p)
		p = h.piece()
	}
	heard := before[len(before)-1].frames
	least := heard[len(heard)-1] + uint32(rate*pause/time.Second*8/10)
	first := uint32(0)
	for ; first == 0; p = h.piece() {
		for _, f := range p.frames {
			if first == 0 {
				first = f
			}
		}
	}
	assert.Greater(t, first, least, "nothing of the pause is told")
}

func TestTheSpeakerEndsWithItsSoundServer(t *testing.T) {
	t.Parallel()
	s := startSoundServer(t)
	d := s.drive(speaker)
	h := d.open(t, speaker)
	h.watchSpeaker(true)
	h.piece()
	require.NoError(t, s.protocol.Process.Kill())
	for {
		if _, err := h.actions.Receive(&driverv1alpha1.DriverMessage{}); err != nil {
			break
		}
	}
	require.Eventually(t, func() bool {
		said, err := os.ReadFile(d.log)
		return err == nil && strings.Contains(string(said), "the sound server: ")
	}, 5*time.Second, 5*time.Millisecond, "the driver says why it ends")
}

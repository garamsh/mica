//go:build plugins_real

package plugins

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/e2e/plugins/mark"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	rate = 48000
	// beat is the samples the host sends at a time, 10 ms.
	beat = rate / 100
	// clockPort is where the guest tells its time.
	clockPort = 2000
)

// running answers how many processes of the sound plugin run, and the memory of them all in KiB, each with
// its share of what they have in common.
func (m *machine) running() (processes, kib int) {
	m.t.Helper()
	// Each is started with a path of the plugin's, or is one that its server starts by its name.
	out, err := m.run(`processes=0 kib=0
for p in /proc/[0-9]*; do
  [ $p != /proc/$$ ] || continue
  case $(tr '\0' ' ' 2>/dev/null <$p/cmdline) in */lib/mica-sound/* | "wireplumber "* | "flock "*) ;; *) continue ;; esac
  pss=$(sed -n 's/^Pss: *\([0-9]*\) kB/\1/p' $p/smaps_rollup 2>/dev/null)
  processes=$((processes + 1)) kib=$((kib + ${pss:-0}))
done
echo $processes $kib`)
	require.NoError(m.t, err)
	_, err = fmt.Sscan(out, &processes, &kib)
	require.NoError(m.t, err, "%q", out)
	return processes, kib
}

// sound begins the guest's program e2e/plugins/sound as a user's shell would, with what the plugin put into
// the environment, and waits for its first line when it has one.
func (m *machine) sound(args, first string) *program {
	m.t.Helper()
	p, err := m.begin(". /etc/profile && exec /tmp/sound " + args)
	require.NoError(m.t, err)
	for !strings.HasPrefix(p.out.String(), first) {
		more, err := p.more()
		require.NoError(m.t, err)
		require.True(m.t, more, "sound %s wrote %q", args, p.out.String())
	}
	return p
}

// clock is how far the guest's clock is ahead of this machine's, and by how much that may be wrong.
type clock struct{ ahead, wrong time.Duration }

// clock asks the guest for its time, and takes the answer that came fastest.
func (m *machine) clock() clock {
	m.t.Helper()
	_, raw, err := m.connect(clockPort)
	require.NoError(m.t, err)
	defer raw.Close()
	best := clock{wrong: time.Hour}
	for range 500 {
		asked := mark.Now()
		_, err := raw.Write([]byte{0})
		require.NoError(m.t, err)
		var answer [8]byte
		_, err = io.ReadFull(raw, answer[:])
		require.NoError(m.t, err)
		if wrong := (mark.Now() - asked) / 2; wrong < best.wrong {
			best = clock{time.Duration(binary.LittleEndian.Uint64(answer[:])) - asked - wrong, wrong}
		}
	}
	return best
}

// delays says how long marks took from one machine to the other, by the guest's clock before and after.
func delays(before, after clock, all []time.Duration) string {
	slices.Sort(all)
	at := func(percent int) float64 { return float64(all[(len(all)-1)*percent/100].Microseconds()) / 1000 }
	return fmt.Sprintf("p50 %.1f ms, p99 %.1f ms, max %.1f ms of %d; the clocks are known to %v and moved by %v",
		at(50), at(99), at(100), len(all), max(before.wrong, after.wrong), (after.ahead - before.ahead).Abs())
}

// came answers for each mark when its first sample was heard, and 0 where it was not, once it has seen that
// nothing was heard twice or out of order, and nearly all of it was heard. A VM on a machine that it shares
// may stand still for longer than the 2.7 ms that are kept ahead of the sound. Silence then stands between
// two samples of a mark, or the sound server drops some. That the drivers lose none is for e2e/devices.
func came(t *testing.T, heard []mark.Heard) (at [mark.Count]time.Duration) {
	t.Helper()
	missing, err := mark.Missing(heard, 1, mark.Count)
	require.NoError(t, err)
	require.Less(t, missing, mark.Count*mark.Samples/20)
	begun := 0
	for _, h := range heard {
		if h.From == 0 {
			at[h.Number-1] = h.At
			begun++
		}
	}
	if cut := len(heard) - begun; cut > 0 || missing > 0 {
		t.Logf("as the VM stood still, silence cut the marks %d times and %d of their samples were dropped", cut, missing)
	}
	return at
}

func (m *machine) theHostHearsWhatAProgramPlays(speaker driverv1alpha1.Declaration) {
	t := m.t
	t.Helper()
	actions := m.open(speaker).actions
	require.NoError(t, actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{
		Watch: &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{Format: &speakerv1alpha1.Format{Rate: rate, Channels: 2}}},
	}}}))
	before := m.clock()
	plays := m.sound("play", "")
	var finder mark.Finder
	var heard []mark.Heard
	// Half a second of silence is the end: the marks come more than ten times as often.
	next, last := uint64(0), uint64(0)
	for len(heard) == 0 || next < last+rate/2 {
		said := &driverv1alpha1.DriverMessage{}
		_, err := actions.Receive(said)
		require.NoError(t, err)
		at := mark.Now()
		s := said.GetEvent().GetSound()
		require.NotNil(t, s, "%v", said)
		require.Equal(t, next, s.GetPosition(), "no gap and nothing twice")
		var samples []int16
		for raw := s.GetSamples(); len(raw) > 0; raw = raw[4:] {
			left, right := binary.LittleEndian.Uint16(raw), binary.LittleEndian.Uint16(raw[2:])
			require.Equal(t, left, right)
			samples = append(samples, int16(left))
		}
		next += uint64(len(samples))
		if ended := finder.Take(samples, at); len(ended) > 0 {
			heard, last = append(heard, ended...), next
		}
	}
	after := m.clock()
	played, err := plays.end()
	require.NoError(t, err)
	first, rest, _ := strings.Cut(strings.TrimSpace(played), "\n")
	kept, err := strconv.Atoi(first)
	require.NoError(t, err)
	var took []time.Duration
	heardAt := came(t, heard)
	for i, line := range strings.Split(rest, "\n") {
		var number int
		var at time.Duration
		_, err := fmt.Sscan(line, &number, (*int64)(&at))
		require.NoError(t, err, "%q", line)
		require.Equal(t, i+1, number)
		if heardAt[i] > 0 {
			took = append(took, heardAt[i]-(at-(before.ahead+after.ahead)/2))
		}
	}
	t.Logf("from a program in the guest that plays until the host has it: %s; %.1f ms of it the sound server keeps for the program",
		delays(before, after, took), float64(kept)*1000/rate)
}

// speak begins a Speak.
func (d device) speak(t *testing.T, id, epoch uint64) {
	t.Helper()
	require.NoError(t, d.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: &driverv1alpha1.Perform{
		Id: id, Epoch: epoch, ValidFor: durationpb.New(10 * time.Second),
		Action: &driverv1alpha1.Perform_Microphone{Microphone: &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{
			Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: rate, Channels: 1}},
		}}},
	}}}))
}

// say sends samples of a Speak.
func (d device) say(id uint64, position int, samples []int16, last bool) error {
	raw := make([]byte, 0, 2*len(samples))
	for _, s := range samples {
		raw = binary.LittleEndian.AppendUint16(raw, uint16(s))
	}
	return d.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_MicrophoneSound{MicrophoneSound: &driverv1alpha1.MicrophoneSound{
		Id: id, Sound: &microphonev1alpha1.Sound{Position: uint64(position), Samples: raw, Last: last},
	}}})
}

// until receives what the driver says until it is what is waited for.
func (d device) until(t *testing.T, is func(*driverv1alpha1.DriverMessage) bool) {
	t.Helper()
	for said := (&driverv1alpha1.DriverMessage{}); !is(said); {
		said = &driverv1alpha1.DriverMessage{}
		_, err := d.actions.Receive(said)
		require.NoError(t, err)
	}
}

// ended waits for the end of a Speak.
func (d device) ended(t *testing.T, id uint64, outcome driverv1alpha1.Outcome) {
	t.Helper()
	d.until(t, func(said *driverv1alpha1.DriverMessage) bool {
		e := said.GetActionEnd()
		if e.GetId() != id {
			return false
		}
		require.Equal(t, outcome.String(), e.GetOutcome().String(), "%s", e.GetDetail())
		return true
	})
}

// recorded answers the marks that a program that records wrote.
func recorded(t *testing.T, p *program) []mark.Heard {
	t.Helper()
	out, err := p.end()
	require.NoError(t, err)
	var all []mark.Heard
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		var h mark.Heard
		_, err := fmt.Sscan(line, &h.Number, &h.From, &h.Samples, (*int64)(&h.At))
		require.NoError(t, err, "%q", line)
		all = append(all, h)
	}
	return all
}

func (m *machine) aProgramHearsWhatTheHostSays(microphone driverv1alpha1.Declaration) {
	t := m.t
	t.Helper()
	d := m.open(microphone)
	before := m.clock()
	records := m.sound("record 8", "records\n")
	const id = 1
	d.speak(t, id, 1)
	sent := make([]time.Duration, mark.Count)
	failed := make(chan error, 1)
	go func() {
		begun := time.Now()
		for n := range mark.Count {
			time.Sleep(time.Until(begun.Add(time.Duration(n) * beat * time.Second / rate)))
			samples := make([]int16, beat)
			copy(samples, mark.Sound(n+1))
			sent[n] = mark.Now()
			if err := d.say(id, n*beat, samples, n+1 == mark.Count); err != nil {
				failed <- err
				return
			}
		}
		failed <- nil
	}()
	d.ended(t, id, driverv1alpha1.Outcome_OUTCOME_DONE)
	require.NoError(t, <-failed)
	after := m.clock()
	var took []time.Duration
	for n, at := range came(t, recorded(t, records)) {
		if at > 0 {
			took = append(took, at-(before.ahead+after.ahead)/2-sent[n])
		}
	}
	t.Logf("from the host that speaks until a program in the guest has it: %s", delays(before, after, took))
}

func (m *machine) aStopLeavesNothingOfTheSound(microphone driverv1alpha1.Declaration) {
	t := m.t
	t.Helper()
	d := m.open(microphone)
	ahead := m.clock().ahead
	records := m.sound("record 4", "records\n")
	// Half a second of marks with no silence between them.
	const said, old = rate / 2 / mark.Samples, 1
	var samples []int16
	for n := range said {
		samples = append(samples, mark.Sound(n+1)...)
	}
	d.speak(t, old, 1)
	require.NoError(t, d.say(old, 0, samples, false))
	d.until(t, func(said *driverv1alpha1.DriverMessage) bool {
		return said.GetActionProgress().GetApplied().GetMicrophone().GetHeard() > 0
	})
	require.NoError(t, d.stop.Send(&driverv1alpha1.StopRequest{Epoch: 2}))
	_, err := d.stop.Receive(&driverv1alpha1.StopAnswer{})
	require.NoError(t, err)
	stopped := mark.Now()
	d.ended(t, old, driverv1alpha1.Outcome_OUTCOME_CANCELLED)
	time.Sleep(time.Second)
	const again, first = 2, said + 1
	d.speak(t, again, 2)
	require.NoError(t, d.say(again, 0, slices.Concat(mark.Sound(first), mark.Sound(first+1)), true))
	d.ended(t, again, driverv1alpha1.Outcome_OUTCOME_DONE)

	all := slices.DeleteFunc(recorded(t, records), func(h mark.Heard) bool { return h.From > 0 })
	var numbers []int
	for _, h := range all {
		numbers = append(numbers, h.Number)
	}
	require.Greater(t, len(numbers), 2, "the control: some was heard before the stop")
	cut := len(numbers) - 2
	late := all[cut-1].At - ahead - stopped
	t.Logf("%d of %d marks were heard, the last %.1f ms after the stop was answered", cut, said, float64(late.Microseconds())/1000)
	assert.Less(t, late, 50*time.Millisecond, "what the program had not taken yet is the most that comes after the stop")
	assert.Equal(t, []int{first, first + 1}, numbers[cut:], "nothing of it comes after the stop")
	assert.IsIncreasing(t, numbers[:cut])
}

func TestTheSoundPluginServesItsSpeakerAndItsMicrophone(t *testing.T) {
	program, err := os.ReadFile(input(t, "SOUND_PROGRAM"))
	require.NoError(t, err)
	for _, b := range plugins(t, input(t, "SOUND_LAYOUT")) {
		t.Run(b.config.Base.OSID+"-"+b.config.Base.OSVersionID, func(t *testing.T) {
			declared, others, err := driverv1alpha1.ParseDeclarations(b.config.Drivers)
			require.NoError(t, err)
			require.Empty(t, others)
			require.Len(t, declared, 2)
			kinds := map[string]driverv1alpha1.Declaration{}
			for _, d := range declared {
				kinds[d.Kind] = d
			}
			speaker, microphone := kinds[computerapi.CapabilitySpeaker], kinds[computerapi.CapabilityMicrophone]
			m := start(t, b.config.Base.Image)
			m.write("/tmp/sound", program)
			_, err = m.run("chmod +x /tmp/sound")
			require.NoError(t, err)

			// With no device on, the node agent gives the guest the plugin without its drivers' services.
			m.turnOn(b)
			services := m.wanted[0].GetServices()
			require.Len(t, services, 2)
			m.wanted[0].Services = nil
			m.services()
			processes, _ := m.running()
			assert.Zero(t, processes, "nothing runs while no device is on")
			m.wanted[0].Services = services
			assert.Len(t, m.services(), 2)
			for _, d := range declared {
				m.listens(d)
			}
			// The server that the second driver starts looks for 5 seconds whether the first one ends.
			kib := 0
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				processes, kib = m.running()
				assert.Equal(c, 6, processes, "the two drivers, and one server with PipeWire, WirePlumber and its wait for the drivers")
			}, ready, 200*time.Millisecond)
			t.Logf("with both devices on: %d KiB in %d processes", kib, processes)

			for _, d := range declared {
				t.Run(strings.ReplaceAll(d.Kind, "/", "-"), func(t *testing.T) {
					drivertest.Run(t, drivertest.Config{Kind: d.Kind, Dial: func(context.Context) (net.Conn, error) {
						_, raw, err := m.connect(d.Port)
						return raw, err
					}})
				})
			}
			m.hangUp()
			m.sound(fmt.Sprintf("clock %d", clockPort), "listens\n")
			m.theHostHearsWhatAProgramPlays(speaker)
			m.aProgramHearsWhatTheHostSays(microphone)
			m.hangUp()
			m.aStopLeavesNothingOfTheSound(microphone)
			m.hangUp()

			m.wanted[0].Services = nil
			m.services()
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				processes, _ := m.running()
				assert.Zero(c, processes)
			}, ready, 200*time.Millisecond, "nothing is left once both devices are off")
		})
	}
}

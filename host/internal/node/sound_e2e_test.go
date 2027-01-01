//go:build e2e_real && plugins_real

package node

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The sound of the marks is what e2e/plugins/mark says it is, which the guest's program e2e/plugins/sound
// plays and records: each sample of mark n is n*markSamples plus its place in the mark.
const (
	markSamples, markCount = 64, 500
	soundRate              = 48000
	// soundBeat is the samples the client sends at a time, 10 ms.
	soundBeat = soundRate / 100
	// soundClock is the guest's port that tells its time.
	soundClock = 2000
)

// monotonic is the time on the clock of the machine that asks, as the guest's program tells it of its own.
func monotonic(t *testing.T) time.Duration {
	var at unix.Timespec
	require.NoError(t, unix.ClockGettime(unix.CLOCK_MONOTONIC, &at))
	return time.Duration(at.Nano())
}

// guestAhead is how far the guest's clock is ahead of this machine's, and by how much that may be wrong,
// from the answer that came fastest.
func guestAhead(t *testing.T, conn net.Conn) (ahead, wrong time.Duration) {
	t.Helper()
	wrong = time.Hour
	for range 500 {
		asked := monotonic(t)
		_, err := conn.Write([]byte{0})
		require.NoError(t, err)
		var answer [8]byte
		_, err = io.ReadFull(conn, answer[:])
		require.NoError(t, err)
		if half := (monotonic(t) - asked) / 2; half < wrong {
			ahead, wrong = time.Duration(binary.LittleEndian.Uint64(answer[:]))-asked-half, half
		}
	}
	return ahead, wrong
}

// soundSession is a session of the agent with a lease of a device of sound, which it gives back as the test
// ends, and its media connection.
func soundSession(t *testing.T, at wire.Endpoint, a *computerv1alpha1.Acquire) (*sessionClient, *sessionMedia) {
	t.Helper()
	c := openSession(t, at, suiteAgent)
	m := c.media()
	a.Role, a.Ttl = roleAgent, durationpb.New(time.Minute)
	c.lease = c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: a}}).GetAcquired().GetLease()
	t.Cleanup(func() {
		c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ReleaseLease{ReleaseLease: &computerv1alpha1.ReleaseLease{Lease: c.lease}}})
	})
	return c, m
}

// How long sound takes from a program in the guest that plays until a client of a session has it, and from
// the client until a program in the guest that records has it. It holds no bound, since the machines it runs
// on do other work too: the lines it logs are for a quiet one.
func TestSoundPlugin_SaysHowLongSoundTakesThroughASession(t *testing.T) {
	sounds := newRealDesks(t, "sound")
	r := sounds.desk(t)
	program, err := os.ReadFile(input(t, "SOUND_PROGRAM"))
	require.NoError(t, err)
	r.write(t, "/tmp/sound", program)
	sound := func(args string) *inGuest {
		return startInGuest(t, r.guest, "chmod +x /tmp/sound; . /etc/profile && exec /tmp/sound "+args)
	}
	require.Equal(t, "listens\n", sound(fmt.Sprintf("clock %d", soundClock)).stdout(1))
	connected, err := r.client.ConnectGuestPort(t.Context(), &v1alpha2.ConnectGuestPortRequest{MachineId: r.vm, Port: soundClock})
	require.NoError(t, err)
	file, err := handover.Receive(t.Context(), handover.Socket(sounds.socket), connected.GetTicket())
	require.NoError(t, err)
	defer file.Close()
	clock, err := net.FileConn(file)
	require.NoError(t, err)
	defer clock.Close()

	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, clock.SetDeadline(time.Now().Add(time.Minute)))
			at := r.listen(t, onSocket)
			t.Run("heard", func(t *testing.T) {
				_, m := soundSession(t, at, &computerv1alpha1.Acquire{Capability: computerapi.CapabilitySpeaker, Mode: computerv1alpha1.Mode_MODE_WATCH,
					Watch: &computerv1alpha1.Acquire_Speaker{Speaker: &speakerv1alpha1.Watch{Format: &speakerv1alpha1.Format{Rate: soundRate, Channels: 2}}}})
				before, wrong := guestAhead(t, clock)
				plays := sound("play")
				var heard [markCount]time.Duration
				// The last mark is the end.
				over := time.AfterFunc(time.Minute, func() { _ = m.conn.Close() })
				defer over.Stop()
				for heard[markCount-1] == 0 {
					s := m.receive().GetEvent().GetSound()
					now := monotonic(t)
					for raw := s.GetSamples(); len(raw) >= 4; raw = raw[4:] {
						if v := int(int16(binary.LittleEndian.Uint16(raw))); v > 0 && v%markSamples == 0 {
							heard[v/markSamples-1] = now
						}
					}
				}
				after, _ := guestAhead(t, clock)
				lines := strings.Split(strings.TrimSpace(plays.stdout(1+markCount)), "\n")
				var took times
				for i, line := range lines[1:] {
					var number int
					var given time.Duration
					_, err := fmt.Sscan(line, &number, (*int64)(&given))
					require.NoError(t, err, "%q", line)
					require.Equal(t, i+1, number)
					if heard[i] > 0 {
						took = append(took, heard[i]-(given-(before+after)/2))
					}
				}
				t.Logf("%s: from a program in the guest that plays until the client has it: %v; the clocks are known to %v and moved by %v",
					name, took, wrong, (after - before).Abs())
			})
			t.Run("spoken", func(t *testing.T) {
				c, m := soundSession(t, at, &computerv1alpha1.Acquire{Capability: computerapi.CapabilityMicrophone, Mode: computerv1alpha1.Mode_MODE_CONTROL})
				before, wrong := guestAhead(t, clock)
				records := sound("record 8")
				require.Equal(t, "records\n", records.stdout(1))
				const key = "speak"
				c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: &computerv1alpha1.Act{
					Lease: c.lease, Key: key, Epoch: c.welcome.GetEpoch(), ExpiresNs: c.welcome.GetNowNs() + uint64(sessionWait),
					Action: &computerv1alpha1.Act_Microphone{Microphone: &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{
						Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: soundRate, Channels: 1}},
					}}},
				}}})
				var sent [markCount]time.Duration
				begun := time.Now()
				for n := range markCount {
					time.Sleep(time.Until(begun.Add(time.Duration(n) * soundBeat * time.Second / soundRate)))
					samples := make([]byte, 2*soundBeat)
					for i := range markSamples {
						binary.LittleEndian.PutUint16(samples[2*i:], uint16((n+1)*markSamples+i))
					}
					sent[n] = monotonic(t)
					m.send(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_MicrophoneSound{MicrophoneSound: &computerv1alpha1.MicrophoneSound{
						Action: key, Epoch: c.welcome.GetEpoch(), Sound: &microphonev1alpha1.Sound{Position: uint64(n * soundBeat), Samples: samples, Last: n+1 == markCount},
					}}})
				}
				// The program writes a line for each piece of a mark that it hears, and ends after its time.
				var written strings.Builder
				for {
					var e struct {
						Stream string          `json:"stream"`
						Data   []byte          `json:"data"`
						Exit   json.RawMessage `json:"exit"`
					}
					require.NoError(t, records.events.Decode(&e))
					if e.Exit != nil {
						break
					}
					if e.Stream == "stdout" {
						written.Write(e.Data)
					}
				}
				after, _ := guestAhead(t, clock)
				var took times
				for line := range strings.SplitSeq(strings.TrimSpace(written.String()), "\n") {
					var number, from, many int
					var got time.Duration
					_, err := fmt.Sscan(line, &number, &from, &many, (*int64)(&got))
					require.NoError(t, err, "%q", line)
					if from == 0 {
						took = append(took, got-(before+after)/2-sent[number-1])
					}
				}
				require.NotEmpty(t, took)
				t.Logf("%s: from the client that speaks until a program in the guest has it: %v; the clocks are known to %v and moved by %v",
					name, took, wrong, (after - before).Abs())
			})
		})
	}
}

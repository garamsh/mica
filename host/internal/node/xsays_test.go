package node

import (
	"fmt"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"net/http"
	"slices"
	"testing"
	"time"
)

// times are how long something took, each time it was done.
type times []time.Duration

func (d times) String() string {
	slices.Sort(d)
	at := func(percent int) time.Duration { return d[(len(d)*percent+99)/100-1].Round(100 * time.Microsecond) }
	return fmt.Sprintf("p50 %v, p95 %v, p99 %v, most %v, of %d", at(50), at(95), at(99), at(100), len(d))
}

// How long a click takes until the client has a picture that names it, and a wake until the client has the
// first picture after it. It holds no bound, since the machines it runs on do other work too: the lines it
// logs are for a quiet one.
func TestXSaysHowLongAClickAndAWakeTakeToBeSeen(t *testing.T) {
	at0 := xlocalAt
	for _, way := range []struct {
		name     string
		onSocket bool
		format   monitorv1alpha1.Format
	}{
		{"unix", true, monitorv1alpha1.Format_FORMAT_XRGB8888},
		{"websocket", false, monitorv1alpha1.Format_FORMAT_H264},
	} {
		t.Run(way.name, func(t *testing.T) {
			s := at0(t)
			at := s.listen(t, way.onSocket)
			c, opened := openSession(t, at, suiteAgent), time.Now()
			m := c.media()
			acquire := func(a *computerv1alpha1.Acquire) string {
				a.Role, a.Ttl = roleAgent, durationpb.New(time.Minute)
				return c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: a}}).GetAcquired().GetLease()
			}
			pointer := acquire(&computerv1alpha1.Acquire{Capability: aPointer, Mode: computerv1alpha1.Mode_MODE_CONTROL})
			acquire(&computerv1alpha1.Acquire{Capability: aMonitor, Mode: computerv1alpha1.Mode_MODE_WATCH, Watch: &computerv1alpha1.Acquire_Monitor{Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{way.format}}}})
			// picture waits for one that shows what it is asked for, and answers it as an observation.
			picture := func(shows func(*computerv1alpha1.EventHeader) bool) uint64 {
				for {
					e := m.receive().GetEvent()
					if e.GetFrame() == nil {
						continue
					}
					if slot := e.GetFrame().GetSlot(); slot != nil {
						m.send(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ReleaseSlot{ReleaseSlot: &computerv1alpha1.ReleaseSlot{Pool: slot.GetPool(), Slot: slot.GetSlot()}}})
					}
					if shows(e.GetHeader()) {
						return e.GetObservation()
					}
				}
			}
			seen := picture(func(*computerv1alpha1.EventHeader) bool { return true })

			var clicks times
			for n := range uint32(200) {
				key := fmt.Sprint("click-", n)
				act := &computerv1alpha1.Act{Lease: pointer, Key: key, Observation: seen, Epoch: c.welcome.GetEpoch(), ExpiresNs: c.welcome.GetNowNs() + uint64(time.Since(opened)+sessionWait), Action: &computerv1alpha1.Act_Pointer{Pointer: &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Click{Click: &pointerv1alpha1.Click{
					At: &pointerv1alpha1.Position{X: 20 + n%40*10, Y: 40 + n/40*10}, Button: 272,
				}}}}}
				began := time.Now()
				c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: act}})
				seen = picture(func(h *computerv1alpha1.EventHeader) bool {
					return slices.ContainsFunc(h.GetCauses(), func(cause *computerv1alpha1.Cause) bool { return cause.GetAction() == key })
				})
				clicks = append(clicks, time.Since(began))
				if n%20 == 0 {
					c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: suiteAgent}}})
				}
			}
			t.Logf("%s: from a click until the client has its picture: %v", way.name, clicks)

			var wakes times
			for range 10 {
				slept := describeComputer(t, at).GetState().GetGeneration()
				require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
				c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: suiteAgent}}})
				began := time.Now()
				require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "wake", "").StatusCode)
				picture(func(h *computerv1alpha1.EventHeader) bool { return h.GetGeneration() > slept })
				wakes = append(wakes, time.Since(began))
			}
			t.Logf("%s: from a wake until the client has the first picture after it: %v", way.name, wakes)
		})
	}
}

package egresslimit_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/network"
)

type fakeCounter struct{ tries map[netip.Addr]network.Tries }

func (f *fakeCounter) Tries(context.Context) (map[netip.Addr]network.Tries, error) {
	out := map[netip.Addr]network.Tries{}
	for a, t := range f.tries {
		out[a] = t
	}
	return out, nil
}

type fakeStopper struct{ stopped []string }

func (f *fakeStopper) StopMachine(_ context.Context, id string, grace time.Duration) error {
	f.stopped = append(f.stopped, id)
	return nil
}

var (
	machineA = egresslimit.Machine{Address: netip.MustParseAddr("10.0.0.9"), MicroVM: "m-a-1", Owner: egresslimit.Owner{Caller: "org-1", Machine: "bot"}}
	machineB = egresslimit.Machine{Address: netip.MustParseAddr("10.0.0.10"), MicroVM: "m-b-1"}
)

type watchRig struct {
	w       *egresslimit.Watch
	counter *fakeCounter
	rt      *fakeStopper
	now     time.Time
	log     *bytes.Buffer
}

// newWatch is a host that stops a Machine past 50 mail packets or 1000 connections in 10 minutes.
func newWatch(t *testing.T) *watchRig {
	stops, err := egresslimit.OpenStops(filepath.Join(t.TempDir(), "stops.json"))
	require.NoError(t, err)
	r := &watchRig{counter: &fakeCounter{tries: map[netip.Addr]network.Tries{}}, rt: &fakeStopper{}, now: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), log: &bytes.Buffer{}}
	r.w = &egresslimit.Watch{
		Tries: r.counter, Runtime: r.rt, Stops: stops, Window: 10 * time.Minute, MailTries: 50, ConnectionTries: 1000,
		Machines: func(context.Context) ([]egresslimit.Machine, error) {
			return []egresslimit.Machine{machineA, machineB}, nil
		},
		Now: func() time.Time { return r.now }, Log: slog.New(slog.NewJSONHandler(r.log, nil)),
	}
	return r
}

func (r *watchRig) pass(t *testing.T, after time.Duration) {
	r.now = r.now.Add(after)
	require.NoError(t, r.w.Once(context.Background()))
}

func TestWatch_StopsAMachineThatTriesMailPortsMoreThanTheMostInTheWindow(t *testing.T) {
	r := newWatch(t)
	r.counter.tries[machineA.Address] = network.Tries{Mail: 50}
	r.counter.tries[machineB.Address] = network.Tries{Mail: 20}
	r.pass(t, 0)
	assert.Empty(t, r.rt.stopped, "50 tries is the most, not more than it")

	r.counter.tries[machineA.Address] = network.Tries{Mail: 51}
	r.pass(t, 15*time.Second)
	assert.Equal(t, []string{"m-a-1"}, r.rt.stopped, "the 51st try in the window stops the Machine, and only it")
	st, ok := r.w.Stops.Get("m-a-1")
	require.True(t, ok, "the stop is kept for the host API to report")
	assert.Equal(t, egresslimit.ReasonEgressLimit, st.Reason)
	assert.Contains(t, st.Detail, "51 packets to a mail port")
	assert.Equal(t, r.now, st.At)
	assert.Contains(t, r.log.String(), `"msg":"egress limit stop","microvm":"m-a-1","caller":"org-1","machine":"bot"`)

	r.pass(t, 15*time.Second)
	assert.Len(t, r.rt.stopped, 1, "a stopped Machine's tries are not counted again")
}

func TestWatch_TriesOlderThanTheWindowDoNotCount(t *testing.T) {
	r := newWatch(t)
	r.counter.tries[machineA.Address] = network.Tries{Mail: 40}
	r.pass(t, 0)
	r.counter.tries[machineA.Address] = network.Tries{Mail: 80}
	r.pass(t, 10*time.Minute)
	assert.Empty(t, r.rt.stopped, "the first 40 fell out of the window before the next 40 came")

	r.counter.tries[machineA.Address] = network.Tries{Mail: 91}
	r.pass(t, time.Minute)
	assert.Equal(t, []string{"m-a-1"}, r.rt.stopped, "40 and 11 within the window are 51")
}

func TestWatch_StopsAMachineThatKeepsHittingItsConnections(t *testing.T) {
	r := newWatch(t)
	r.counter.tries[machineB.Address] = network.Tries{Connections: 1000, Mail: 50}
	r.pass(t, 0)
	assert.Empty(t, r.rt.stopped)
	r.counter.tries[machineB.Address] = network.Tries{Connections: 1001, Mail: 50}
	r.pass(t, 15*time.Second)
	assert.Equal(t, []string{"m-b-1"}, r.rt.stopped)
	st, _ := r.w.Stops.Get("m-b-1")
	assert.Contains(t, st.Detail, "1001 new connections past its number")
}

func TestWatch_ACountLowerThanTheLastCountsFromZero(t *testing.T) {
	r := newWatch(t)
	r.counter.tries[machineA.Address] = network.Tries{Mail: 40}
	r.pass(t, 0)
	r.counter.tries[machineA.Address] = network.Tries{Mail: 11}
	r.pass(t, 15*time.Second)
	assert.Equal(t, []string{"m-a-1"}, r.rt.stopped, "after the table was replaced its 11 are new tries")
}

func TestWatch_TriesOfAnAddressNoMachineHoldsStopNothing(t *testing.T) {
	r := newWatch(t)
	r.counter.tries[netip.MustParseAddr("10.0.0.77")] = network.Tries{Mail: 500}
	r.counter.tries[machineA.Address] = network.Tries{Mail: 51}
	r.pass(t, 0)
	assert.Equal(t, []string{"m-a-1"}, r.rt.stopped, "the Machine past its most is stopped; the address of none is passed over")
}

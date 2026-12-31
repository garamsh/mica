package computer

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/host/internal/devices/outbox"
	"github.com/garamsh/mica/lib/computerapi"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func TestRetry_WaitsLongerEachTimeAndGivesUp(t *testing.T) {
	var r retry
	var waits []time.Duration
	for {
		wait, ok := r.after(0)
		if !ok {
			break
		}
		waits = append(waits, wait)
	}
	require.Len(t, waits, mostEnds-1)
	assert.Equal(t, []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second}, waits[:3])
	assert.Equal(t, mostWait, waits[mostEnds-2])

	wait, ok := r.after(steady)
	assert.True(t, ok, "one that was up for long is not one that ends again and again")
	assert.Equal(t, firstWait, wait)
}

func TestAccounts(t *testing.T) {
	start := time.Now()
	agent := devices.MonitorOptions{Caller: "agent", Session: "1", Readers: 1}
	person := devices.MonitorOptions{Caller: "person", Session: "p", Readers: 1, ForPerson: true}
	other := devices.MonitorOptions{Caller: "other", Session: "2", Readers: 4}

	t.Run("a caller has four pools for one reader, or the same slots in fewer", func(t *testing.T) {
		var a accounts
		for range callerPools {
			_, err := a.open(agent, start)
			require.NoError(t, err)
		}
		_, err := a.open(agent, start)
		require.ErrorIs(t, err, devices.ErrLimit)
		for range 2 {
			_, err = a.open(other, start)
			require.NoError(t, err, "another caller has a share of its own")
		}
		_, err = a.open(devices.MonitorOptions{Caller: "third", Readers: 1}, start)
		require.ErrorIs(t, err, devices.ErrLimit, "all together")

		_, err = a.open(person, start)
		require.NoError(t, err, "the room for a person")
		_, err = a.open(person, start)
		require.ErrorIs(t, err, devices.ErrLimit, "is one pool")
		wide := person
		wide.Caller, wide.Readers = "another person", 2
		_, err = a.open(wide, start)
		require.ErrorIs(t, err, devices.ErrLimit, "for one reader")

		a.sessionEnded("1")
		_, err = a.open(agent, start)
		require.NoError(t, err)
	})

	t.Run("new ones are bounded by the minute", func(t *testing.T) {
		var a accounts
		for i := range newPools {
			_, err := a.open(agent, start.Add(time.Duration(i)*time.Second))
			require.NoError(t, err)
			a.sessionEnded("1")
		}
		forPerson := agent
		forPerson.ForPerson = true
		_, err := a.open(agent, start.Add(59*time.Second))
		require.ErrorIs(t, err, devices.ErrLimit, "what ended sessions hold is not counted")
		for range newPools {
			_, err := a.open(forPerson, start.Add(59*time.Second))
			require.NoError(t, err, "the room for a person has its own")
			a.sessionEnded("1")
		}
		_, err = a.open(forPerson, start.Add(59*time.Second))
		require.ErrorIs(t, err, devices.ErrLimit, "which ends too")
		_, err = a.open(agent, start.Add(time.Minute))
		require.NoError(t, err)
		_, err = a.open(other, start.Add(3*time.Minute))
		require.NoError(t, err)
		assert.Len(t, a.opened, 1, "what is older is forgotten")
	})
}

func TestDone_LeavesOutTheFirst(t *testing.T) {
	var d done
	for id := range uint64(maxAfter) {
		d.add(id+1, id)
	}
	assert.Zero(t, d.before)
	d.add(maxAfter+1, maxAfter)
	assert.Len(t, d.ids, maxAfter)
	assert.Equal(t, uint64(2), d.before)
	assert.Equal(t, uint64(2), d.ids[0])

	shown := d.shownBy(4)
	assert.Equal(t, []uint64{2, 3, 4}, shown.ids, "of an action that ended while picture 4 was there nothing shows on it")
	assert.Equal(t, uint64(2), shown.before)
	assert.Equal(t, uint64(5), d.ids[0])
	assert.Zero(t, d.before)
	assert.Empty(t, d.shownBy(4).ids)
}

func TestRecord_KnowsThePictureOfATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r record
		before := time.Now()
		assert.Zero(t, r.asOf(before))
		time.Sleep(time.Second)
		for range 3 {
			r.add(&monitorv1alpha1.Frame{Size: &monitorv1alpha1.Size{Width: 1, Height: 1}}, false, 1, 1)
			time.Sleep(time.Second)
		}
		assert.Zero(t, r.asOf(before), "none had come")
		assert.Equal(t, uint64(1), r.asOf(before.Add(time.Second)))
		assert.Equal(t, uint64(2), r.asOf(before.Add(2500*time.Millisecond)))
		assert.Equal(t, uint64(3), r.asOf(time.Now()))
		r.forget()
		assert.Zero(t, r.asOf(time.Now()))
	})
}

func TestRecord(t *testing.T) {
	rect := func(x, y, w, h uint32) *monitorv1alpha1.Rect {
		return &monitorv1alpha1.Rect{X: x, Y: y, Width: w, Height: h}
	}
	size := &monitorv1alpha1.Size{Width: 100, Height: 100}
	show := func(r *record, size *monitorv1alpha1.Size, skipped uint64, damage ...*monitorv1alpha1.Rect) uint64 {
		r.add(&monitorv1alpha1.Frame{Size: size, Damage: damage, Skipped: skipped}, false, 1, 1)
		return r.last
	}
	is := func(r *record, number uint64, area *monitorv1alpha1.Rect, same, known bool) {
		t.Helper()
		gotSame, gotKnown := r.unchanged(number, area)
		assert.Equal(t, []bool{same, known}, []bool{gotSame, gotKnown})
	}
	var r record
	is(&r, 0, rect(0, 0, 1, 1), false, false)
	first := show(&r, size, 0)
	is(&r, first, rect(0, 0, 100, 100), true, true)
	is(&r, first+1, rect(0, 0, 1, 1), false, false)
	show(&r, size, 2, rect(10, 10, 5, 5))
	second := show(&r, size, 0, rect(50, 50, 1, 1))
	is(&r, first, rect(12, 12, 1, 1), false, true)
	is(&r, first, rect(15, 10, 5, 5), true, true)
	is(&r, first, rect(0, 0, 10, 100), true, true)
	is(&r, first, rect(1<<32-1, 0, 1<<32-1, 1<<32-1), true, true)
	is(&r, second, rect(50, 50, 1, 1), true, true)
	damage, skipped := r.between(first, r.last)
	assert.Len(t, damage, 2)
	assert.Equal(t, uint64(3), skipped, "two the driver left out and one between")
	damage, skipped = r.between(first, first+1)
	assert.Len(t, damage, 1)
	assert.Equal(t, uint64(2), skipped)
	damage, _ = r.between(second, first)
	assert.Empty(t, damage)
	damage, _ = r.between(0, r.last)
	assert.Empty(t, damage, "all of it may have changed")

	show(&r, &monitorv1alpha1.Size{Width: 50, Height: 100}, 0, rect(0, 0, 1, 1))
	is(&r, second, rect(40, 40, 1, 1), false, true)

	last := r.last
	for range maxPictures {
		show(&r, r.size, 0, rect(0, 0, 1, 1))
	}
	is(&r, last, rect(5, 5, 1, 1), false, false)
	is(&r, last+1, rect(5, 5, 1, 1), true, true)

	before := show(&r, size, 1<<63)
	r.add(&monitorv1alpha1.Frame{Size: size, Skipped: 1 << 63}, true, 1, 1)
	is(&r, before, rect(0, 0, 100, 100), true, true)
	r.add(&monitorv1alpha1.Frame{Size: size, Damage: []*monitorv1alpha1.Rect{rect(1, 1, 1, 1)}, Skipped: 1 << 63}, true, 1, 1)
	is(&r, before, rect(1, 1, 1, 1), false, true)
	is(&r, before, rect(2, 2, 1, 1), true, true)
	damage, skipped = r.between(before, r.last)
	assert.Len(t, damage, 1, "one of the same pixels adds nothing")
	assert.Equal(t, uint64(2<<32+1), skipped, "what the driver says it left out does not run over")
	r.add(&monitorv1alpha1.Frame{Size: &monitorv1alpha1.Size{Width: 1, Height: 1}}, true, 1, 1)
	is(&r, before, rect(2, 2, 1, 1), false, true)

	many := show(&r, size, 0)
	for range maxDamage + 1 {
		show(&r, size, 0, rect(0, 0, 1, 1))
	}
	damage, _ = r.between(many+1, r.last)
	assert.Len(t, damage, maxDamage)
	damage, _ = r.between(many, r.last)
	assert.Empty(t, damage, "more parts than are told apart")

	r.add(&monitorv1alpha1.Frame{Size: size}, false, 9, 7)
	r.add(&monitorv1alpha1.Frame{Size: size}, false, 9, 8)
	p, number, there := r.of(9)
	assert.Equal(t, []any{uint64(8), r.last, true}, []any{p.at, number, there}, "the latest")
	_, _, there = r.of(10)
	assert.False(t, there)

	r.forget()
	is(&r, r.last, rect(5, 5, 1, 1), false, false)
	assert.Greater(t, show(&r, size, 0), last)
}

// silent is a guest whose driver is reached at once.
type silent struct{}

func (silent) Open(context.Context, string) (*Connections, error) { return &Connections{}, nil }

func TestAttach_EndsAProcessThatDoesNotSayWhetherADeviceIsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, theirs := net.Pipe()
		defer theirs.Close()
		c := &Computer{cfg: Config{Guest: silent{}}}
		p := &process{conn: conn, over: make(chan struct{}), out: outbox.New(wire.NewConn(conn, driver.MaxRelayed), conn, sendTime, maxQueued, nil)}
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _, _ = c.attach(ctx, p, &device{Device: Device{Capability: computerapi.CapabilityKeyboard}}) }()
		over := func() bool {
			synctest.Wait()
			select {
			case <-p.over:
				return true
			default:
				return false
			}
		}
		time.Sleep(upTime - time.Millisecond)
		assert.False(t, over())
		time.Sleep(2 * time.Millisecond)
		assert.True(t, over())
		assert.ErrorContains(t, p.err, "did not say within 15s")
		cancel()
	})
}

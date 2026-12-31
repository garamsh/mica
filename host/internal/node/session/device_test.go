package session

import (
	"context"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	monitor  = computerapi.CapabilityMonitor
	pointer  = computerapi.CapabilityPointer
	keyboard = computerapi.CapabilityKeyboard

	speaker    = computerapi.CapabilitySpeaker
	microphone = computerapi.CapabilityMicrophone
	elements   = computerapi.CapabilityElements

	reasonHeld     = computerv1alpha1.RefusalReason_REFUSAL_REASON_HELD
	reasonDown     = computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN
	reasonBusy     = computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY
	reasonStale    = computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE
	reasonRequired = computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED
	reasonReused   = computerv1alpha1.RefusalReason_REFUSAL_REASON_KEY_REUSED

	done      = computerv1alpha1.Outcome_OUTCOME_DONE
	cancelled = computerv1alpha1.Outcome_OUTCOME_CANCELLED
	uncertain = computerv1alpha1.Outcome_OUTCOME_UNCERTAIN

	// letsGo is how long the devices take to be neutral.
	letsGo = 100 * time.Millisecond
)

// driven is devices whose every step the test takes. An action ends when the test says so, or as
// cancelled by a Neutral.
type driven struct {
	t *testing.T

	mu sync.Mutex
	// refuse is what Perform answers while it is set, and silent has Neutral answer that nobody did.
	refuse error
	silent bool
	to     devices.Listener
	given  []devices.Action
	// neutrals are the devices that were made neutral, in order.
	neutrals []string
	held     map[string]bool
	watch    *drivenWatch
	trees    *drivenTrees
	sounds   *drivenSounds
	// busy has Sound take nothing. spoken is what it took.
	busy     bool
	spoken   []*microphonev1alpha1.Sound
	pools    uint64
	pictures uint64
	changed  bool
}

func (d *driven) Capabilities() []*computerv1alpha1.Capability {
	return []*computerv1alpha1.Capability{
		{Name: keyboard, Detail: &computerv1alpha1.Capability_Keyboard{Keyboard: &keyboardv1alpha1.Description{MaxTextBytes: 8}}},
		{Name: monitor, Detail: &computerv1alpha1.Capability_Monitor{Monitor: &monitorv1alpha1.Description{
			Size: size(100, 50), MaxSize: size(200, 100), Formats: []monitorv1alpha1.Format{raw, film}, MaxReaders: 4,
		}}},
		{Name: pointer, Detail: &computerv1alpha1.Capability_Pointer{Pointer: &pointerv1alpha1.Description{Buttons: []uint32{1}}}},
		{Name: "scent/v1alpha1"},
		{Name: speaker, Detail: &computerv1alpha1.Capability_Speaker{Speaker: &speakerv1alpha1.Description{Formats: []*speakerv1alpha1.Format{heard}}}},
		{Name: microphone, Detail: &computerv1alpha1.Capability_Microphone{Microphone: &microphonev1alpha1.Description{Formats: []*microphonev1alpha1.Format{spoken}, MaxAhead: 1 << 40}}},
		{Name: elements, Detail: &computerv1alpha1.Capability_Elements{Elements: &elementsv1alpha1.Description{MaxNodes: 100}}},
	}
}

func size(width, height uint32) *monitorv1alpha1.Size {
	return &monitorv1alpha1.Size{Width: width, Height: height}
}

func (d *driven) Perform(a devices.Action) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refuse != nil {
		return d.refuse
	}
	if n := len(d.given); n > 0 {
		assert.Greater(d.t, a.ID, d.given[n-1].ID)
	}
	d.given = append(d.given, a)
	return nil
}

func (d *driven) Cancel(id uint64) { go d.to.Ended(devices.End{ID: id, Outcome: cancelled}) }

func (d *driven) Neutral(_ context.Context, capability string) (bool, error) {
	time.Sleep(letsGo)
	d.mu.Lock()
	d.neutrals = append(d.neutrals, capability)
	silent, given := d.silent, slices.Clone(d.given)
	d.mu.Unlock()
	for _, a := range given {
		if a.Capability == capability {
			d.to.Ended(devices.End{ID: a.ID, Outcome: cancelled}) // One that ended has no other end.
		}
	}
	return !silent, nil
}

func (d *driven) Hold(capability string, held bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held[capability] = held
}

func (d *driven) Unchanged(picture uint64, _ *monitorv1alpha1.Rect) (same, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.changed, picture > 0
}

// keys answers those of the actions that were given to a device, and end ends the latest of all.
func (d *driven) keys(capability string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var keys []string
	for _, a := range d.given {
		if a.Capability == capability {
			keys = append(keys, a.Request.GetKey())
		}
	}
	return keys
}

func (d *driven) end(applied *driverv1alpha1.Applied) {
	d.mu.Lock()
	id := d.given[len(d.given)-1].ID
	d.mu.Unlock()
	d.to.Ended(devices.End{ID: id, Outcome: done, Applied: applied, FromGuest: true})
}

func (d *driven) set(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

// takeNeutrals answers what was made neutral since it was asked last.
func (d *driven) takeNeutrals() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	was := d.neutrals
	d.neutrals = nil
	return was
}

// drivenWatch is the one watch of the screen.
type drivenWatch struct {
	d      *driven
	show   func(devices.Frame)
	pool   uint64
	told   bool
	freed  []slot
	wholes int
	closed bool
	// film says that it is in H.264, and behinds is how often a client was too slow for that.
	film    bool
	behinds int
}

func (d *driven) WatchMonitor(o devices.MonitorOptions, show func(devices.Frame)) (devices.MonitorWatch, error) {
	if len(o.Formats) == 0 || o.Formats[0] != raw && o.Formats[0] != film {
		return nil, devices.ErrFormat
	}
	d.pools++
	d.watch = &drivenWatch{d: d, show: show, pool: d.pools, film: o.Formats[0] == film}
	return d.watch, nil
}

const (
	raw  = monitorv1alpha1.Format_FORMAT_XRGB8888
	film = monitorv1alpha1.Format_FORMAT_H264
)

func (w *drivenWatch) Format() monitorv1alpha1.Format {
	if w.film {
		return film
	}
	return raw
}
func (w *drivenWatch) Behind() { w.behinds++ }
func (w *drivenWatch) Whole()  { w.wholes++ }
func (w *drivenWatch) Close()  { w.closed = true }
func (w *drivenWatch) SetReaders(readers uint32) (uint64, error) {
	if readers > 2 {
		return 0, devices.ErrLimit
	}
	w.d.pools++
	w.pool, w.told = w.d.pools, false
	return w.pool, nil
}
func (w *drivenWatch) Release(pool uint64, at uint32) {
	w.freed = append(w.freed, slot{pool: pool, slot: at})
}

// picture shows one in a slot of the watch's pool, of the actions done since the one before.
func (w *drivenWatch) picture(t *testing.T, at uint32, of *monitorv1alpha1.Size, damage []*monitorv1alpha1.Rect, after ...uint64) {
	w.d.pictures++
	f := devices.Frame{Picture: w.d.pictures, After: after, Message: &monitorv1alpha1.Frame{
		Size: of, Whole: true, Damage: damage, Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: w.pool, Slot: at}},
	}}
	if !w.told {
		w.told = true
		file, err := os.CreateTemp(t.TempDir(), "pool")
		require.NoError(t, err)
		defer file.Close()
		f.Pool = &devices.Pool{ID: w.pool, Slots: 3, SlotBytes: 1 << 16, File: file}
	}
	w.show(f)
}

func (d *driven) SessionEnded(string) {}
func (d *driven) Close()              {}

// controlled are the devices that take actions.
var controlled = slices.DeleteFunc(slices.Clone(served), func(name string) bool { return !controllable(name) })

// onDevices is run for a computer with every device, which are up.
func onDevices(t *testing.T, test func(t *testing.T, c *Computer, d *driven)) {
	t.Helper()
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		d := &driven{t: t, held: map[string]bool{}}
		d.to = c.TurnOn(d)
		for _, name := range served {
			d.to.Up(name)
		}
		test(t, c, d)
	})
}

// onHost opens a session as who, whose client is on the computer's host.
func onHost(t *testing.T, c *Computer, who Principal) *client {
	t.Helper()
	cl := open(t, c, who)
	cl.s.attach(true, func() {})
	return cl
}

func controls(capability string, role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: capability, Role: role, Mode: computerv1alpha1.Mode_MODE_CONTROL, Ttl: durationpb.New(time.Minute),
	}}}
}

func watches(role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: monitor, Role: role, Mode: computerv1alpha1.Mode_MODE_WATCH, Ttl: durationpb.New(time.Minute),
		Watch: &computerv1alpha1.Acquire_Monitor{Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{raw, film}}},
	}}}
}

func (c *client) controls(capability string) string {
	c.t.Helper()
	return c.must(controls(capability, c.role)).GetAcquired().GetLease()
}

// act asks for an action that holds for 30 seconds, in the epoch the session has.
func (c *client) act(lease, key string, action any, edit ...func(*computerv1alpha1.Act)) *computerv1alpha1.ControlRequest {
	c.s.c.mu.Lock()
	a := &computerv1alpha1.Act{Lease: lease, Key: key, Epoch: c.s.epoch, ExpiresNs: c.s.c.nowNS() + uint64(30*time.Second)}
	c.s.c.mu.Unlock()
	switch action := action.(type) {
	case *keyboardv1alpha1.Action:
		a.Action = &computerv1alpha1.Act_Keyboard{Keyboard: action}
	case *pointerv1alpha1.Action:
		a.Action = &computerv1alpha1.Act_Pointer{Pointer: action}
	case *monitorv1alpha1.Action:
		a.Action = &computerv1alpha1.Act_Monitor{Monitor: action}
	case *elementsv1alpha1.Action:
		a.Action = &computerv1alpha1.Act_Elements{Elements: action}
	case *microphonev1alpha1.Action:
		a.Action = &computerv1alpha1.Act_Microphone{Microphone: action}
	}
	for _, e := range edit {
		e(a)
	}
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: a}}
}

func typing(text string) *keyboardv1alpha1.Action {
	return &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: text}}}
}

func moving(x, y uint32) *pointerv1alpha1.Action {
	return &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Move{Move: &pointerv1alpha1.Move{To: &pointerv1alpha1.Position{X: x, Y: y}}}}
}

func resizing(width, height uint32) *monitorv1alpha1.Action {
	return &monitorv1alpha1.Action{Action: &monitorv1alpha1.Action_Resize{Resize: &monitorv1alpha1.Resize{Size: size(width, height)}}}
}

func from(observation uint64) func(*computerv1alpha1.Act) {
	return func(a *computerv1alpha1.Act) { a.Observation = observation }
}

// end waits for the end of an action and answers its outcome.
func (c *client) end(key string) computerv1alpha1.Outcome {
	c.t.Helper()
	return c.next(func(e *computerv1alpha1.ControlEvent) bool { return e.GetActionEnd().GetKey() == key }).GetActionEnd().GetOutcome()
}

func (c *client) stateIs(is func(*computerv1alpha1.State) bool) *computerv1alpha1.State {
	c.t.Helper()
	return c.next(func(e *computerv1alpha1.ControlEvent) bool { return e.GetState() != nil && is(e.GetState()) }).GetState()
}

func neutralOf(capability string) func(*computerv1alpha1.ControlEvent) bool {
	return func(e *computerv1alpha1.ControlEvent) bool { return e.GetDeviceNeutral().GetCapability() == capability }
}

func TestAPersonTakesTheDevices(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent, person := open(t, c, anAgent), open(t, c, aPerson)
		agents, persons := agent.controls(keyboard), person.controls(keyboard)
		agent.must(agent.act(agents, "runs", typing("a")))
		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(agents, "waits", typing("a")))
		before := c.generation

		person.must(person.act(persons, "first", typing("b")))
		d.set(func() { d.refuse = nil })
		assert.Equal(t, []string{"runs"}, d.keys(keyboard), "the person's waits until the devices are neutral")
		agent.refused(reasonHeld, agent.act(agents, "late", typing("a")))
		assert.Equal(t, cancelled, agent.end("waits"))
		state := agent.stateIs((*computerv1alpha1.State).GetPersonActive)
		assert.Equal(t, before+1, state.GetGeneration())
		assert.Equal(t, cancelled, agent.end("runs"))
		synctest.Wait()
		assert.ElementsMatch(t, controlled, d.takeNeutrals())
		assert.Equal(t, []string{"runs", "first"}, d.keys(keyboard))
		d.end(nil)
		assert.Equal(t, done, person.end("first"))
		person.must(person.act(persons, "second", typing("b")))
		assert.Empty(t, d.takeNeutrals(), "only the first action takes the devices")
		assert.Equal(t, before+1, c.generation)

		person.must(release(persons))
		agent.refused(reasonHeld, agent.act(agents, "early", typing("a")))
		state = agent.stateIs(func(s *computerv1alpha1.State) bool { return !s.GetPersonActive() })
		assert.Equal(t, before+2, state.GetGeneration())
		assert.ElementsMatch(t, controlled, d.takeNeutrals(), "nothing the person held down passes to the agent")
		agent.must(agent.act(agents, "now", typing("a")))
	})
}

func TestAPersonIsStill(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		person := open(t, c, aPerson)
		r := controls(keyboard, rolePerson)
		r.GetAcquire().Still = durationpb.New(2 * time.Second)
		lease := person.must(r).GetAcquired().GetLease()
		active := func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.person.active
		}
		person.must(person.act(lease, "long", typing("a")))
		time.Sleep(5 * time.Second)
		assert.True(t, active(), "an action that goes on is not stillness")
		d.end(nil)
		time.Sleep(1900 * time.Millisecond)
		person.must(person.act(lease, "again", typing("a")))
		d.end(nil)
		time.Sleep(1900 * time.Millisecond)
		assert.True(t, active())
		d.takeNeutrals()
		time.Sleep(150 * time.Millisecond)
		// The devices are being made neutral, and the person goes on.
		person.must(person.act(lease, "back", typing("a")))
		time.Sleep(letsGo)
		assert.True(t, active())
		assert.Equal(t, []string{"long", "again", "back"}, d.keys(keyboard))
		d.end(nil)
		time.Sleep(3 * time.Second)
		assert.False(t, active())
	})
}

func TestADeviceWhoseDriverEnds(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(keyboard)
		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(lease, "waits", typing("a")))
		before := c.generation
		d.to.Down(keyboard)
		assert.Equal(t, uncertain, agent.end("waits"))
		assert.False(t, agent.next(neutralOf(keyboard)).GetDeviceNeutral().GetConfirmed())
		agent.refused(reasonDown, agent.act(lease, "down", typing("a")))
		agent.refused(reasonDown, controls(keyboard, roleAgent))
		assert.Equal(t, before+1, c.generation)
		d.set(func() { d.refuse = nil })
		d.to.Up(keyboard)
		assert.Equal(t, before+2, c.generation)
		agent.must(agent.act(lease, "up", typing("a")))
		assert.Equal(t, []string{"up"}, d.keys(keyboard))
	})
}

func TestADeviceThatCannotTakeAnActionYet(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(keyboard)
		d.set(func() { d.refuse = devices.ErrBusy })
		agent.refused(reasonBusy, agent.act(lease, "busy", typing("a")))
		d.set(func() { d.refuse = devices.ErrTooLong })
		agent.refused(reasonInvalid, agent.act(lease, "long", typing("a")))
		// It knows of a change it did not tell yet.
		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(lease, "1", typing("a"), func(a *computerv1alpha1.Act) { a.ExpiresNs = c.nowNS() + uint64(time.Second) }))
		agent.must(agent.act(lease, "2", typing("a")))
		agent.must(agent.act(lease, "3", typing("a")))
		agent.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Cancel{Cancel: &computerv1alpha1.Cancel{Key: "2"}}})
		assert.Equal(t, cancelled, agent.end("2"))
		time.Sleep(2 * time.Second)
		assert.Equal(t, computerv1alpha1.Outcome_OUTCOME_EXPIRED, agent.end("1"))
		d.set(func() { d.refuse = nil })
		time.Sleep(pumpAgain)
		agent.must(agent.act(lease, "4", typing("a")))
		assert.Equal(t, []string{"3", "4"}, d.keys(keyboard))

		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(lease, "5", typing("a")))
		agent.must(release(lease))
		assert.Equal(t, cancelled, agent.end("5"))
		d.set(func() { d.refuse = nil })
		time.Sleep(time.Second)
		assert.Equal(t, []string{"3", "4"}, d.keys(keyboard), "nothing is done under a lease that ended")
	})
}

func TestADeviceThatWentNeutralIsAskedToBe(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		agent.controls(pointer)
		held := func() []uint32 {
			return agent.next(func(e *computerv1alpha1.ControlEvent) bool { return e.GetPointer() != nil }).GetPointer().GetHeld()
		}
		d.to.State(pointer, &driverv1alpha1.DriverEvent{HappenedNs: 7, Event: &driverv1alpha1.DriverEvent_Pointer{Pointer: &pointerv1alpha1.State{Held: []uint32{1}}}})
		assert.Equal(t, []uint32{1}, held())
		d.to.WentNeutral(pointer)
		assert.True(t, agent.next(neutralOf(pointer)).GetDeviceNeutral().GetConfirmed())
		assert.Equal(t, []string{pointer}, d.takeNeutrals())
		assert.Empty(t, held(), "its driver does not say so itself")
	})
}

func TestTheDevicesAreTurnedOff(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent, person := onHost(t, c, anAgent), open(t, c, aPerson)
		agents, watched := agent.controls(keyboard), agent.must(watches(roleAgent)).GetAcquired().GetLease()
		commands := agent.lease(time.Minute)
		persons := person.controls(pointer)
		runs := agent.act(agents, "runs", typing("a"))
		agent.must(runs)
		c.TurnOff()
		assert.Equal(t, uncertain, agent.end("runs"))
		for _, lease := range []string{agents, watched} {
			l := agent.next(lost).GetLeaseLost()
			assert.Equal(t, lease, l.GetLease())
			assert.Equal(t, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_DEVICE_GONE, l.GetReason())
		}
		assert.True(t, d.watch.closed)
		agent.refused(reasonUnsupported, controls(keyboard, roleAgent))
		agent.refused(reasonGone, agent.act(agents, "gone", typing("a")))
		assert.Len(t, c.Description("c", nil, true).GetCapabilities(), 2)
		d.to.Down(keyboard) // What the old ones still say is nobody's.
		d.to.Ended(devices.End{ID: 1, Outcome: done})
		assert.True(t, agent.must(runs).GetAccepted().GetRepeated())
		assert.Equal(t, uncertain, agent.end("runs"), "it is told again")
		agent.must(start(commands, "k"))

		again := &driven{t: t, held: map[string]bool{}}
		again.to = c.TurnOn(again)
		person.refused(reasonDown, controls(keyboard, rolePerson))
		again.to.Up(keyboard)
		person.controls(keyboard)
		person.refused(reasonGone, release(persons))
	})
}

func TestAKeyOfAnActionIsRememberedAMinute(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(keyboard)
		ends := func() int { return len(agent.s.endedActs) }
		first := agent.act(lease, "k", typing("a"))
		assert.False(t, agent.must(first).GetAccepted().GetRepeated())
		assert.True(t, agent.must(agent.act(lease, "k", typing("a"))).GetAccepted().GetRepeated(), "a new expiry makes no other action")
		agent.refused(reasonReused, agent.act(lease, "k", typing("b")))
		d.end(nil)
		require.Equal(t, done, agent.end("k"))
		time.Sleep(keyMemory - time.Second)
		agent.must(renew(""))
		assert.True(t, agent.must(agent.act(lease, "k", typing("a"))).GetAccepted().GetRepeated())
		time.Sleep(2 * time.Second)
		assert.False(t, agent.must(agent.act(lease, "k", typing("b"))).GetAccepted().GetRepeated())
		assert.Zero(t, ends())
		assert.Len(t, c.on.acts, 1, "what is forgotten is kept nowhere")
		d.end(nil)
		require.Equal(t, done, agent.end("k"))

		for n := range maxKeys - 1 {
			agent.must(agent.act(lease, strconv.Itoa(n), typing("a")))
			d.end(nil)
		}
		agent.refused(reasonBusy, agent.act(lease, "one more", typing("a")))
		agent.s.Close()
		assert.Empty(t, c.on.acts)
	})
}

func TestAnActionIsChecked(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := onHost(t, c, anAgent)
		keys, points, screen := agent.controls(keyboard), agent.controls(pointer), agent.controls(monitor)
		agent.refused(reasonHeld, controls(keyboard, roleAgent))
		watched := agent.must(watches(roleAgent)).GetAcquired().GetLease()
		m := agent.media()
		press := func(code uint32, text string) *keyboardv1alpha1.Action {
			return &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: code, Text: text}}}}
		}
		clicking := func(button, count uint32) *pointerv1alpha1.Action {
			return &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Click{Click: &pointerv1alpha1.Click{At: &pointerv1alpha1.Position{X: 1}, Button: button, Count: count}}}
		}
		unchanged := func(x, y, width, height uint32) *pointerv1alpha1.Action {
			a := moving(1, 1)
			a.Unchanged = &monitorv1alpha1.Rect{X: x, Y: y, Width: width, Height: height}
			return a
		}
		agent.refused(reasonRequired, agent.act(points, "k", moving(1, 1)))
		agent.refused(reasonRequired, agent.act(points, "k", moving(1, 1), from(1)))
		d.watch.picture(t, 0, size(100, 50), nil)
		seen := m.picture().GetObservation()
		time.Sleep(time.Second)
		late := func(a *computerv1alpha1.Act) { a.ExpiresNs = c.nowNS() }
		for what, tc := range map[string]struct {
			reason computerv1alpha1.RefusalReason
			act    *computerv1alpha1.ControlRequest
		}{
			"no key":              {reasonInvalid, agent.act(keys, "", typing("a"))},
			"no lease":            {reasonGone, agent.act("lease", "k", typing("a"))},
			"another device":      {reasonInvalid, agent.act(points, "k", typing("a"))},
			"a watch":             {reasonInvalid, agent.act(watched, "k", resizing(10, 10))},
			"an old epoch":        {reasonHalted, agent.act(keys, "k", typing("a"), func(a *computerv1alpha1.Act) { a.Epoch-- })},
			"no expiry":           {reasonInvalid, agent.act(keys, "k", typing("a"), func(a *computerv1alpha1.Act) { a.ExpiresNs = 0 })},
			"a far expiry":        {reasonInvalid, agent.act(keys, "k", typing("a"), func(a *computerv1alpha1.Act) { a.ExpiresNs += uint64(maxValidity) })},
			"a past expiry":       {computerv1alpha1.RefusalReason_REFUSAL_REASON_EXPIRED, agent.act(keys, "k", typing("a"), late)},
			"nothing":             {reasonInvalid, agent.act(keys, "k", &keyboardv1alpha1.Action{})},
			"no text":             {reasonInvalid, agent.act(keys, "k", typing(""))},
			"a long text":         {reasonInvalid, agent.act(keys, "k", typing("123456789"))},
			"no such key":         {reasonInvalid, agent.act(keys, "k", press(maxCode+1, ""))},
			"a key's long text":   {reasonInvalid, agent.act(keys, "k", press(1, "123456789"))},
			"a large size":        {reasonInvalid, agent.act(screen, "k", resizing(201, 10))},
			"no size":             {reasonInvalid, agent.act(screen, "k", resizing(0, 10))},
			"no action":           {reasonInvalid, agent.act(points, "k", &pointerv1alpha1.Action{})},
			"no such button":      {reasonInvalid, agent.act(points, "k", clicking(2, 1), from(seen))},
			"four clicks":         {reasonInvalid, agent.act(points, "k", clicking(1, 4), from(seen))},
			"beside the frame":    {reasonInvalid, agent.act(points, "k", moving(100, 1), from(seen))},
			"below the frame":     {reasonInvalid, agent.act(points, "k", moving(1, 50), from(seen))},
			"no area":             {reasonInvalid, agent.act(points, "k", unchanged(0, 0, 0, 1), from(seen))},
			"an area beside":      {reasonInvalid, agent.act(points, "k", unchanged(99, 0, 2, 1), from(seen))},
			"an area below":       {reasonInvalid, agent.act(points, "k", unchanged(0, 49, 1, 1<<32-1), from(seen))},
			"a frame never given": {reasonRequired, agent.act(points, "k", moving(1, 1), from(seen+1))},
		} {
			t.Log(what)
			agent.refused(tc.reason, tc.act)
		}
		assert.Empty(t, d.given, "a refused action does nothing")

		agent.must(agent.act(points, "same", unchanged(99, 49, 1, 1), from(seen)))
		d.end(nil)
		d.set(func() { d.changed = true })
		agent.refused(reasonStale, agent.act(points, "changed", unchanged(99, 49, 1, 1), from(seen)))
		for n := range maxPending {
			agent.must(agent.act(points, strconv.Itoa(n), moving(99, 49), from(seen)))
		}
		agent.refused(reasonBusy, agent.act(points, "more", moving(1, 1), from(seen)))
	})
}

func TestAWatchThatIsRefused(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := onHost(t, c, anAgent)
		for what, change := range map[string]func(*computerv1alpha1.Acquire){
			"no mode":          func(a *computerv1alpha1.Acquire) { a.Mode = 0 },
			"no formats":       func(a *computerv1alpha1.Acquire) { a.Watch = nil },
			"too many readers": func(a *computerv1alpha1.Acquire) { a.GetMonitor().Readers = 5 },
			"stillness":        func(a *computerv1alpha1.Acquire) { a.Still = durationpb.New(time.Second) },
			"a control":        func(a *computerv1alpha1.Acquire) { a.Mode = computerv1alpha1.Mode_MODE_CONTROL },
		} {
			r := watches(roleAgent)
			change(r.GetAcquire())
			t.Log(what)
			agent.refused(reasonInvalid, r)
		}
		other := watches(roleAgent)
		other.GetAcquire().GetMonitor().Formats = []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_UNSPECIFIED}
		agent.refused(reasonUnsupported, other)
		other = watches(roleAgent)
		other.GetAcquire().Capability = keyboard
		agent.refused(reasonUnsupported, other)
		other.GetAcquire().Capability = "scent/v1alpha1"
		agent.refused(reasonUnsupported, other)
		agent.refused(reasonUnsupported, controls(speaker, roleAgent))
		for _, name := range []string{speaker, elements} {
			other.GetAcquire().Capability = name
			agent.refused(reasonInvalid, other)
		}
		other = listens()
		other.GetAcquire().GetSpeaker().Format.Rate = 8000
		agent.refused(reasonUnsupported, other)
		assert.Empty(t, agent.s.leases)

		network := open(t, c, anAgent)
		other = watches(roleAgent)
		other.GetAcquire().GetMonitor().Formats = []monitorv1alpha1.Format{raw}
		network.refused(reasonUnsupported, other)
		formats := func(onHost bool) []monitorv1alpha1.Format {
			return c.Description("c", nil, onHost).GetCapabilities()[2].GetMonitor().GetFormats()
		}
		assert.Equal(t, []monitorv1alpha1.Format{raw, film}, formats(true))
		assert.Equal(t, []monitorv1alpha1.Format{film}, formats(false))
	})
}

func (c *client) media() media {
	c.t.Helper()
	return runner{client: c}.media()
}

// picture waits for the next picture.
func (m media) picture() *computerv1alpha1.MediaEvent {
	m.t.Helper()
	for {
		if msg := m.receive(); msg.GetEvent().GetFrame() != nil {
			return msg.GetEvent()
		}
	}
}

func (m media) gives(pool uint64, at uint32) {
	m.m.Handle(&computerv1alpha1.MediaRequest{Id: 3, Request: &computerv1alpha1.MediaRequest_ReleaseSlot{ReleaseSlot: &computerv1alpha1.ReleaseSlot{Pool: pool, Slot: at}}})
}

func TestAWatchOfASlowClient(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := onHost(t, c, anAgent)
		keys := agent.controls(keyboard)
		lease := agent.must(watches(roleAgent)).GetAcquired().GetLease()
		w := d.watch
		at := func(x uint32) []*monitorv1alpha1.Rect { return []*monitorv1alpha1.Rect{{X: x, Width: 1, Height: 1}} }
		w.picture(t, 0, size(100, 50), nil)
		m := agent.media()
		assert.Equal(t, []slot{{1, 0}}, w.freed, "a new connection begins with a picture from now")
		w.picture(t, 1, size(100, 50), at(1))
		opened := m.receive().GetPoolOpened()
		assert.True(t, proto.Equal(&computerv1alpha1.PoolOpened{Pool: 1, Lease: lease, Slots: 3, SlotBytes: 1 << 16}, opened), "%v", opened)
		first := m.picture()
		assert.Empty(t, first.GetFrame().GetDamage(), "the first is all new")
		assert.Equal(t, uint64(1), first.GetFrame().GetSkipped())

		agent.must(agent.act(keys, "a", typing("a")))
		d.end(nil)
		agent.must(agent.act(keys, "b", typing("a")))
		d.end(nil)
		w.picture(t, 0, size(100, 50), at(1), 1)
		w.picture(t, 2, size(100, 50), at(2), 2, 99)
		assert.Equal(t, []slot{{1, 0}, {1, 0}}, w.freed, "what nobody was given is given back")
		next := m.picture()
		assert.Len(t, next.GetFrame().GetDamage(), 2, "since the one the client has")
		assert.Equal(t, uint64(1), next.GetFrame().GetSkipped())
		assert.Equal(t, uint32(2), next.GetFrame().GetSlot().GetSlot())
		require.Len(t, next.GetHeader().GetCauses(), 2)
		assert.Equal(t, "b", next.GetHeader().GetCauses()[1].GetAction())
		assert.Equal(t, monitor, next.GetHeader().GetSource())

		m.gives(1, 1)
		assert.Equal(t, slot{1, 1}, w.freed[2])
		m.gives(1, 1)
		assert.Equal(t, reasonInvalid, m.refusal().GetReason(), "it gave that one back")
		m.gives(7, 1)
		assert.Equal(t, reasonGone, m.refusal().GetReason())

		// The slots of a connection that is gone are given back, and the pool is given again.
		wholes, old := w.wholes, m.m
		m = agent.media()
		assert.Equal(t, slot{1, 2}, w.freed[3])
		assert.Greater(t, w.wholes, wholes)
		w.picture(t, 0, size(100, 50), at(3))
		late, _ := old.next()
		assert.Nil(t, late, "a Receive that began before gets none of it")
		assert.Equal(t, uint64(1), m.receive().GetPoolOpened().GetPool())
		assert.Empty(t, m.picture().GetFrame().GetDamage())

		readers := func(n uint32) *computerv1alpha1.ControlRequest {
			return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SetReaders{SetReaders: &computerv1alpha1.SetReaders{Lease: lease, Readers: n}}}
		}
		agent.refused(reasonInvalid, readers(5))
		agent.refused(reasonLimit, readers(3))
		assert.Equal(t, uint64(2), agent.must(readers(2)).GetReadersSet().GetPool())
		assert.Equal(t, uint64(1), m.receive().GetPoolClosed().GetPool())
		w.picture(t, 0, size(100, 50), at(4))
		assert.Equal(t, uint64(2), m.receive().GetPoolOpened().GetPool())
		assert.Empty(t, m.picture().GetFrame().GetDamage())
		agent.must(release(lease))
		assert.Equal(t, uint64(2), m.receive().GetPoolClosed().GetPool())
		assert.True(t, w.closed)
		w.picture(t, 1, size(100, 50), at(4)) // It was on its way.
	})
}

func TestTheScreenHasAnotherSize(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent, person := onHost(t, c, anAgent), onHost(t, c, aPerson)
		screen, points := agent.controls(monitor), agent.controls(pointer)
		agent.must(watches(roleAgent))
		m := agent.media()
		resized := func(width, height uint32) *driverv1alpha1.Applied {
			return &driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: size(width, height)}}}
		}
		see := func(of *monitorv1alpha1.Size) uint64 {
			d.watch.picture(t, 0, of, nil)
			return m.picture().GetObservation()
		}
		seen := see(size(100, 50))
		before := c.generation
		agent.must(agent.act(screen, "same", resizing(100, 50)))
		d.end(resized(100, 50))
		assert.Equal(t, before+1, c.generation, "also for the size it had")
		agent.refused(reasonStale, agent.act(points, "k", moving(1, 1), from(seen)))

		agent.must(agent.act(screen, "other", resizing(50, 20)))
		d.end(resized(50, 20))
		freed := len(d.watch.freed)
		d.watch.picture(t, 1, size(100, 50), nil)
		assert.Len(t, d.watch.freed, freed+1, "one of the screen before is left out")
		d.to.Resized(size(50, 20))
		seen = see(size(50, 20))
		agent.refused(reasonInvalid, agent.act(points, "k", moving(50, 1), from(seen)))

		// The screen told of it before the action's end.
		before = c.generation
		agent.must(agent.act(screen, "told", resizing(60, 20)))
		d.to.Resized(size(60, 20))
		d.end(resized(60, 20))
		assert.Equal(t, before+1, c.generation)

		// A driver that says a size its screen does not have hides it only so long.
		agent.must(agent.act(screen, "wrong", resizing(70, 20)))
		d.end(resized(70, 20))
		time.Sleep(oldPictures)
		seen = see(size(60, 20))

		// What a person saw holds when the devices change hands, and not for another screen.
		personPoints := person.controls(pointer)
		person.must(watches(rolePerson))
		pm := person.media()
		d.watch.picture(t, 0, size(60, 20), nil)
		saw := pm.picture().GetObservation()
		person.must(person.act(personPoints, "takes", moving(1, 1), from(saw)))
		time.Sleep(letsGo)
		person.must(person.act(personPoints, "goes on", moving(1, 1), from(saw)))
		d.set(func() { d.refuse = devices.ErrDown })
		person.must(person.act(personPoints, "waits", moving(1, 1), from(saw)))
		d.to.Resized(size(70, 20))
		assert.Equal(t, cancelled, person.end("waits"), "it was decided from another screen")
		person.refused(reasonStale, person.act(personPoints, "stale", moving(1, 1), from(saw)))
		_ = seen
	})
}

func TestAHaltOfTheComputerLetsTheDevicesGo(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent, person := open(t, c, anAgent), open(t, c, aPerson)
		agents, persons := agent.controls(keyboard), person.controls(pointer)
		agent.must(agent.act(agents, "runs", typing("a")))
		person.must(halt(computerScope, rolePerson))
		assert.Equal(t, cancelled, agent.end("runs"))
		person.next(neutralOf(monitor))
		synctest.Wait()
		assert.ElementsMatch(t, controlled, d.takeNeutrals())
		agent.must(renew(""))
		agent.refused(reasonHalted, agent.act(agents, "halted", typing("a")))

		press := &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: 1}}}
		person.must(person.act(persons, "holds", press))
		time.Sleep(2 * letsGo)
		d.takeNeutrals()
		agent.must(halt(computerScope, roleAgent))
		agent.must(halt(sessionScope, 0))
		time.Sleep(letsGo)
		assert.Empty(t, d.takeNeutrals(), "a person's hold goes on")
		person.must(halt(sessionScope, 0))
		assert.Equal(t, cancelled, person.end("holds"))
		assert.Equal(t, []string{pointer}, d.takeNeutrals(), "what the session controls")
	})
}

func TestTheEndOfTheSessionsLetsTheDevicesGo(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(keyboard)
		assert.True(t, d.held[keyboard])
		agent.must(agent.act(lease, "holds", typing("a")))
		c.Close()
		assert.Equal(t, []string{keyboard}, d.takeNeutrals(), "before Close returns")
		assert.False(t, d.held[keyboard])
	})
}

func TestADeviceThatDoesNotAnswer(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		agent.controls(keyboard)
		d.set(func() { d.silent = true })
		agent.must(halt(sessionScope, 0))
		assert.False(t, agent.next(neutralOf(keyboard)).GetDeviceNeutral().GetConfirmed())
	})
}

func TestADeviceOfAComputerThatSleeps(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		lease := agent.controls(keyboard)
		before := c.generation
		c.Sleep()
		agent.refused(reasonAsleep, agent.act(lease, "asleep", typing("a")))
		for _, name := range served {
			d.to.Down(name)
		}
		up := func(name string) {
			time.Sleep(time.Second)
			d.to.Up(name)
		}
		c.wake = func(context.Context) error { c.Wake(); go up(pointer); return nil }
		agent.controls(pointer)
		assert.True(t, agent.next(func(e *computerv1alpha1.ControlEvent) bool {
			return neutralOf(pointer)(e) && e.GetDeviceNeutral().GetConfirmed()
		}) != nil, "its driver let everything go")
		assert.Greater(t, c.generation, before)
		agent.refused(reasonDown, agent.act(lease, "not up yet", typing("a")))
		up(keyboard)
		agent.must(agent.act(lease, "up", typing("a")))
		assert.Equal(t, []string{"up"}, d.keys(keyboard), "a lease outlives a sleep")
	})
}

// films shows a picture in H.264 of so many bytes, of the action of an ID.
func (w *drivenWatch) films(whole bool, of *monitorv1alpha1.Size, bytes int, after uint64) {
	w.d.pictures++
	w.show(devices.Frame{Picture: w.d.pictures, After: []uint64{after}, Message: &monitorv1alpha1.Frame{
		Size: of, Format: film, Whole: whole, Damage: []*monitorv1alpha1.Rect{{Width: 1, Height: 1}}, Pixels: &monitorv1alpha1.Frame_Data{Data: make([]byte, bytes)},
	}})
}

func TestAWatchOverTheNetwork(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		keys, points := agent.controls(keyboard), agent.controls(pointer)
		got := agent.must(watches(roleAgent)).GetAcquired()
		assert.Equal(t, film, got.GetFormat())
		agent.refused(reasonUnsupported, &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SetReaders{SetReaders: &computerv1alpha1.SetReaders{Lease: got.GetLease(), Readers: 1}}})
		m := agent.media()
		screen, w := size(100, 50), d.watch
		w.films(false, screen, 1, 0)
		w.films(true, screen, 1, 0)
		first := m.picture()
		assert.True(t, first.GetFrame().GetWhole(), "a new connection begins with a whole one")
		assert.Equal(t, uint64(1), first.GetFrame().GetSkipped())
		assert.Empty(t, first.GetFrame().GetDamage())

		// Every one waits, in order.
		agent.must(agent.act(keys, "a", typing("a")))
		d.end(nil)
		for n := range 3 {
			w.films(false, screen, 10+n, uint64(n))
		}
		for n := range 3 {
			e := m.picture()
			assert.Len(t, e.GetFrame().GetData(), 10+n)
			assert.Len(t, e.GetFrame().GetDamage(), 1)
			assert.Zero(t, e.GetFrame().GetSkipped())
			assert.Equal(t, n == 1, len(e.GetHeader().GetCauses()) == 1)
		}

		// A client that is too slow goes on with a whole one.
		for n := range maxWaiting + 1 {
			w.films(false, screen, 1, uint64(n))
		}
		assert.Equal(t, 1, w.behinds)
		w.films(false, screen, 1, 0)
		w.films(true, screen, 1, 0)
		w.films(false, screen, 2, 0)
		next := m.picture()
		assert.True(t, next.GetFrame().GetWhole())
		assert.Equal(t, uint64(maxWaiting+2), next.GetFrame().GetSkipped())
		assert.Empty(t, next.GetFrame().GetDamage())
		assert.Len(t, next.GetHeader().GetCauses(), 1, "of what it was not given too")
		assert.Len(t, m.picture().GetFrame().GetData(), 2)

		// So it does when they are too many bytes, and a whole one that comes then is kept.
		w.films(false, screen, maxWaitingBytes/2, 0)
		w.films(true, screen, maxWaitingBytes/2+1, 0)
		assert.Equal(t, 1, w.behinds)
		next = m.picture()
		assert.Len(t, next.GetFrame().GetData(), maxWaitingBytes/2+1)
		assert.Equal(t, uint64(1), next.GetFrame().GetSkipped())

		// One of another screen is left out, and what follows is none without a whole one.
		sizes := agent.controls(monitor)
		seen := next.GetObservation()
		agent.must(agent.act(sizes, "resizes", resizing(50, 20)))
		wholes := w.wholes
		d.end(&driverv1alpha1.Applied{Applied: &driverv1alpha1.Applied_Monitor{Monitor: &monitorv1alpha1.Applied{Size: size(50, 20)}}})
		assert.Greater(t, w.wholes, wholes)
		w.films(true, screen, 1, 0)
		assert.Equal(t, 2, w.behinds)
		w.films(false, size(50, 20), 1, 0)
		w.films(true, size(50, 20), 7, 0)
		next = m.picture()
		assert.Len(t, next.GetFrame().GetData(), 7)
		agent.refused(reasonStale, agent.act(points, "stale", moving(1, 1), from(seen)))
		agent.must(agent.act(points, "k", moving(49, 19), from(next.GetObservation())))

		w.films(false, size(50, 20), 1, 0)
		agent.must(release(got.GetLease()))
		assert.True(t, w.closed)
		assert.Empty(t, w.freed, "it has no slots")
	})
}

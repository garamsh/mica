// Package computerfake is an in-memory computer that serves the whole Computer contract, version
// v1alpha1, for the tests of a client. It runs no program of the machine it is on: its commands are
// the few the conformance suite names, and its screen shows a text field and a button. A click and a
// key change what it shows, so a client sees the effect of what it does.
package computerfake

import (
	"crypto/rand"
	"encoding/hex"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	agent  = computerv1alpha1.Role_ROLE_AGENT
	person = computerv1alpha1.Role_ROLE_PERSON
)

// The bounds of the contract, and what this computer chose where the contract leaves it.
const (
	defaultTTL      = 10 * time.Second
	minTTL          = time.Second
	maxTTL          = time.Minute
	maxValidity     = time.Minute
	keyMemory       = time.Minute
	treeMemory      = time.Minute
	sessionTTL      = time.Minute
	killGrace       = 5 * time.Second
	keptProcess     = 10 * time.Minute
	keptOutputBytes = 64 << 10
	inputWindow     = 64 << 10
	maxPending      = 4
	maxReaders      = 8
	maxTextBytes    = 4096
	maxNodes        = 64
	soundRate       = 48000
	maxAhead        = soundRate
	tickEvery       = 5 * time.Millisecond
	restartDelay    = 200 * time.Millisecond
	// maxSessions is how many a caller may have, and maxAllSessions how many all callers.
	maxSessions    = 16
	maxAllSessions = 32
	maxLeases      = 32
	// maxProcesses is how many a caller may run in each role, and maxRoleProcesses how many all callers of a role.
	maxProcesses     = 64
	maxRoleProcesses = 128
	// maxWaiting is how many requests of a session wait for their turn.
	maxWaiting  = 32
	maxKeyBytes = 128
	maxUnread   = 4 << 20
	// maxPoolSlots is the most slots the pools of a caller have, and maxAllPoolSlots those of all.
	maxPoolSlots    = 32
	maxAllPoolSlots = 64
	// maxNewPools is how many pools a caller's requests may open in a minute, and how many
	// more in the room that is kept for a person.
	maxNewPools = 16
	// stopWait is how long a device may take to answer a stop.
	stopWait = time.Second
)

// Caller is who a credential speaks for.
type Caller struct {
	Name string
	// Actor is who acts for Name, if someone does; a caller with an actor is an agent.
	Actor string
	// KeyThumbprint binds the token to a key, as cnf.jkt does; empty leaves it unbound.
	KeyThumbprint string
}

func (c Caller) same(o Caller) bool { return c.Name == o.Name && c.Actor == o.Actor }

// newPool is when a request of caller opened a pool.
type newPool struct {
	caller Caller
	at     time.Time
	// kept says that it is in the room that is kept for a person.
	kept bool
}

// Ask is one question to the policy.
type Ask struct {
	Caller Caller
	// Action is one of the contract's, or of the node API's for a base call.
	Action computerapi.Action
	// Role is set with ActionRoleAssume.
	Role computerv1alpha1.Role
	// Device is set with ActionDeviceWatch and ActionDeviceControl, such as "monitor".
	Device string
}

// Decision is the policy's answer.
type Decision int

// The decisions.
const (
	Allow Decision = iota
	Refuse
	Unavailable
)

// Options are what a computer is made with.
type Options struct {
	// Callers are who each bearer token speaks for.
	Callers map[string]Caller
	// SocketCaller is who a request with no token on a Unix socket speaks for; nil refuses it.
	SocketCaller *Caller
	// Policy answers each question; nil allows everything. It is called from many goroutines.
	Policy func(Ask) Decision
	// Without names the capabilities this computer does not have, such as "speaker/v1alpha1".
	Without []string
	// Origins are the origins of the browser's pages that may open a session, as an operator lists them.
	Origins []string
	// SessionTTL is how long a session lasts without a renewal; a minute, as the contract has it, when
	// it is 0.
	SessionTTL time.Duration
}

// Computer is a fake computer. It serves the paths below its URL as an http.Handler.
type Computer struct {
	opts Options
	mux  *http.ServeMux
	made time.Time
	id   string

	mu sync.Mutex
	// changed wakes whoever waits for something to send.
	changed *sync.Cond
	closed  bool
	stop    chan struct{}

	power      computerv1alpha1.Power
	generation uint64
	// solid is the generation of the last resize or wake, before which no observation holds for a
	// person either.
	solid    uint64
	haltedBy computerv1alpha1.Role
	// personSince is when the person who has the devices last did something; zero is nobody.
	personSince time.Time
	// newPools are the pools requests opened within the last minute.
	newPools []newPool

	sessions map[string]*session
	// entering are the callers of the upgrades that have a place and no session yet.
	entering map[*Caller]struct{}
	devices  map[string]*device
	desk     desk
	procs    map[string]*process
	calls    map[*call]struct{}
	files    map[string]*file
	ports    map[int]struct{}
	last     uint64
	// expired are the bearer tokens that no longer hold.
	expired map[string]bool
	proofs  *dpop.Verifier
	faults  map[fault]bool
	// drawsLate has a click show the pointer where it came to, and what the program drew soon after.
	drawsLate bool
	// arrivals numbers the halts of the computer as they arrive, and lastHalt is the latest carried out.
	arrivals, lastHalt uint64
}

// New makes a running computer. The caller closes it.
func New(opts Options) *Computer {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	c := &Computer{
		opts: opts, made: time.Now(), id: hex.EncodeToString(id), stop: make(chan struct{}),
		power: computerv1alpha1.Power_POWER_RUNNING, generation: 1, solid: 1,
		sessions: map[string]*session{}, entering: map[*Caller]struct{}{}, devices: map[string]*device{}, procs: map[string]*process{},
		calls: map[*call]struct{}{}, files: map[string]*file{"/": {dir: true}, "/tmp": {dir: true}},
		ports: map[int]struct{}{}, expired: map[string]bool{}, proofs: dpop.NewFirstVerifier(), faults: map[fault]bool{},
	}
	if c.opts.SessionTTL == 0 {
		c.opts.SessionTTL = sessionTTL
	}
	c.changed = sync.NewCond(&c.mu)
	c.desk.init(320, 200)
	for _, name := range devices {
		if !slices.Contains(opts.Without, name) {
			c.devices[name] = &device{name: name, held: map[computerv1alpha1.Role]*lease{}}
		}
	}
	c.routes()
	go c.run()
	return c
}

// Close ends every connection and command.
func (c *Computer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	close(c.stop)
	for _, s := range slices.Collect(maps.Values(c.sessions)) {
		c.endSession(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_COMPUTER_GONE)
	}
	for call := range c.calls {
		call.prog.signal(sigKill)
	}
	c.changed.Broadcast()
}

// EndDevice ends the program of a device, such as "keyboard/v1alpha1", as a crash does. It is
// started again shortly after.
func (c *Computer) EndDevice(capability string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.devices[capability]; d != nil {
		c.endDevice(d)
	}
}

// StallDevice makes the program of a device answer nothing any more, until it is started again.
func (c *Computer) StallDevice(capability string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.devices[capability]; d != nil {
		d.stalled = true
	}
}

func (c *Computer) endDevice(d *device) {
	d.stalled, d.unanswered = false, time.Time{}
	c.endActions(d, computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	c.desk.letGo(d.name)
	d.restarts = time.Now().Add(restartDelay)
	c.tellNeutral(d, false)
	c.deviceChanged()
}

// deviceChanged makes what clients saw stale, since a device's program ended or is there again.
func (c *Computer) deviceChanged() {
	if !c.faults[faultDeviceEndKeepsGeneration] {
		c.raise(true)
	}
	c.tellState()
}

// startAgain has the device of a program that is there again shown anew.
func (c *Computer) startAgain(d *device) {
	d.restarts = time.Time{}
	c.deviceChanged()
	for _, s := range c.sessions {
		for _, l := range s.leases {
			if l.capability == d.name && l.watch != nil {
				l.watch.changedWhole()
				if l.watch.pool != nil {
					c.replacePool(s, l, l.watch.pool.readers)
				}
			}
		}
	}
	c.changed.Broadcast()
}

// SetExpired makes a bearer token expire, or hold again.
func (c *Computer) SetExpired(token string, expired bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expired[token] = expired
}

func (c *Computer) run() {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			c.mu.Lock()
			c.tick(time.Now())
			c.mu.Unlock()
		}
	}
}

// tick does what time brings: leases that end, a person who is still, devices that play or start
// again, processes that are killed or forgotten.
func (c *Computer) tick(now time.Time) {
	for _, s := range slices.Collect(maps.Values(c.sessions)) {
		if now.After(s.until) && !c.faults[faultSessionNeedsNoRenewal] {
			c.endSession(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_NOT_RENEWED)
			continue
		}
		for _, l := range slices.Collect(maps.Values(s.leases)) {
			if now.After(l.until) && !c.faults[faultLeaseNeverEnds] {
				c.loseLease(l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_EXPIRED)
			}
		}
	}
	c.settlePerson(now)
	for _, d := range c.devices {
		if !d.restarts.IsZero() && now.After(d.restarts) {
			c.startAgain(d)
		}
		if !d.unanswered.IsZero() && now.Sub(d.unanswered) > stopWait {
			c.endDevice(d)
		}
		c.pump(d, now)
	}
	for id, p := range c.procs {
		if !p.killAt.IsZero() && now.After(p.killAt) && c.power == computerv1alpha1.Power_POWER_RUNNING {
			p.killAt = time.Time{}
			p.prog.signal(sigKill)
		}
		if p.end != nil && now.Sub(p.ended) > keptProcess {
			delete(c.procs, id)
		}
	}
	c.playSpeaker(now)
}

func (c *Computer) nowNS() uint64 { return c.at(time.Now()) }

func (c *Computer) at(t time.Time) uint64 { return uint64(t.Sub(c.made)) }

// next answers a number no other thing of this computer has.
func (c *Computer) next() uint64 {
	c.last++
	return c.last
}

func (c *Computer) state() *computerv1alpha1.State {
	return &computerv1alpha1.State{Power: c.power, Generation: c.generation, HaltedBy: c.haltedBy, PersonActive: !c.personSince.IsZero()}
}

// raise makes what clients saw stale; solid says it is so for a person too.
func (c *Computer) raise(solid bool) {
	c.generation++
	if solid {
		c.solid = c.generation
	}
	for _, s := range c.sessions {
		// What is of an earlier generation is refused by its number alone.
		s.observed = slices.DeleteFunc(s.observed, func(o *observation) bool { return o.generation < c.solid })
		for _, l := range s.leases {
			if l.watch != nil {
				l.watch.changedWhole()
			}
		}
	}
	c.changed.Broadcast()
}

func (c *Computer) tellState() {
	for _, s := range c.sessions {
		s.event("computer", &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_State{State: c.state()}}, "state")
	}
}

func (c *Computer) sleep() {
	if c.power != computerv1alpha1.Power_POWER_RUNNING {
		return
	}
	for _, d := range c.devices {
		c.endActions(d, computerv1alpha1.Outcome_OUTCOME_UNCERTAIN)
	}
	c.power = computerv1alpha1.Power_POWER_ASLEEP
	if c.faults[faultSleepEndsAHalt] {
		c.haltedBy = 0
	}
	c.tellState()
}

func (c *Computer) wake() {
	if c.power == computerv1alpha1.Power_POWER_RUNNING {
		return
	}
	c.power = computerv1alpha1.Power_POWER_RUNNING
	for _, p := range c.procs {
		if p.stopsAtWake && !c.faults[faultWakeForgetsAHalt] {
			p.stop()
		}
	}
	if !c.faults[faultWakeKeepsGeneration] {
		c.raise(true)
	}
	for _, d := range c.devices {
		c.neutral(d)
	}
	for _, s := range c.sessions {
		for _, l := range s.leases {
			if l.watch != nil && l.watch.pool != nil {
				c.replacePool(s, l, l.watch.pool.readers)
			}
		}
	}
	c.tellState()
}

func (c *Computer) describe(binding bool) *computerv1alpha1.Description {
	d := &computerv1alpha1.Description{Id: c.id, State: c.state()}
	for _, name := range base {
		if !slices.Contains(c.opts.Without, name) {
			d.Capabilities = append(d.Capabilities, &computerv1alpha1.Capability{Name: name})
		}
	}
	d.Capabilities = append(d.Capabilities, &computerv1alpha1.Capability{Name: computerapi.CapabilitySession})
	if !slices.Contains(c.opts.Without, computerapi.CapabilityProcess) {
		d.Capabilities = append(d.Capabilities, &computerv1alpha1.Capability{Name: computerapi.CapabilityProcess, Detail: &computerv1alpha1.Capability_Process{
			Process: &computerv1alpha1.ProcessDescription{KeptOutputBytes: keptOutputBytes},
		}})
	}
	for _, name := range devices {
		if c.devices[name] == nil {
			continue
		}
		capability := &computerv1alpha1.Capability{Name: name}
		switch name {
		case computerapi.CapabilityMonitor:
			formats := []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_H264}
			if binding {
				formats = []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888}
			}
			capability.Detail = &computerv1alpha1.Capability_Monitor{Monitor: &monitorv1alpha1.Description{
				Size: c.desk.size(), MaxSize: &monitorv1alpha1.Size{Width: maxWidth, Height: maxHeight}, Formats: formats, MaxReaders: maxReaders,
			}}
		case computerapi.CapabilityPointer:
			capability.Detail = &computerv1alpha1.Capability_Pointer{Pointer: &pointerv1alpha1.Description{Buttons: slices.Clone(buttons), ChecksUnchanged: true}}
		case computerapi.CapabilityKeyboard:
			capability.Detail = &computerv1alpha1.Capability_Keyboard{Keyboard: &keyboardv1alpha1.Description{MaxTextBytes: maxTextBytes}}
		case computerapi.CapabilitySpeaker:
			capability.Detail = &computerv1alpha1.Capability_Speaker{Speaker: &speakerv1alpha1.Description{Formats: []*speakerv1alpha1.Format{{Rate: soundRate, Channels: 2}}}}
		case computerapi.CapabilityMicrophone:
			capability.Detail = &computerv1alpha1.Capability_Microphone{Microphone: &microphonev1alpha1.Description{Formats: []*microphonev1alpha1.Format{{Rate: soundRate, Channels: 1}}, MaxAhead: maxAhead}}
		case computerapi.CapabilityElements:
			capability.Detail = &computerv1alpha1.Capability_Elements{Elements: &elementsv1alpha1.Description{MaxNodes: maxNodes}}
		}
		d.Capabilities = append(d.Capabilities, capability)
	}
	return d
}

func (c *Computer) ask(a Ask) Decision {
	if c.opts.Policy == nil {
		return Allow
	}
	return c.opts.Policy(a)
}

func ttlOf(asked *durationpb.Duration) time.Duration {
	if asked == nil {
		return defaultTTL
	}
	return min(max(asked.AsDuration(), minTTL), maxTTL)
}

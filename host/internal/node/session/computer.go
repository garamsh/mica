// Package session serves the sessions of one computer by the Computer contract, version v1alpha1,
// as message values: what carries them is a binding's. docs/architecture/computer.md states the
// rules, and the CC tags here are its requirements.
package session

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const (
	roleAgent  = computerv1alpha1.Role_ROLE_AGENT
	rolePerson = computerv1alpha1.Role_ROLE_PERSON
)

// Principal is who a session's credential speaks for.
type Principal struct {
	Name string
	// Actor is who acts for Name, if someone does.
	Actor string
	// Expires is when the credential stops holding; zero is never.
	Expires time.Time
	// Credential is what the Authority needs to decide for this caller again.
	Credential any
}

// caller is what tells one caller from another: a caller acting through an actor is another one.
type caller struct{ name, actor string }

func (p Principal) caller() caller { return caller{name: p.Name, actor: p.Actor} }

// Ask is one question to the policy.
type Ask struct {
	Action computerapi.Action
	// Role is set with ActionRoleAssume.
	Role computerv1alpha1.Role
	// Device is set with ActionDeviceWatch and ActionDeviceControl, such as "monitor".
	Device string
	// Fresh asks past any cached decision.
	Fresh bool
}

// Decision is the policy's answer.
type Decision int

// The decisions. The zero value refuses.
const (
	Refuse Decision = iota
	Allow
	Unavailable
)

// Renewal is the credential a Renew brings.
type Renewal struct {
	Token string
	Proof string
	// Nonce is the challenge the proof answers.
	Nonce string
}

// Authority decides what a caller may do. It is called from many goroutines, and never while the
// computer is locked.
type Authority interface {
	Decide(ctx context.Context, p Principal, a Ask) Decision
	// Renew verifies the credential of a renewal against p, and answers who it speaks for now.
	Renew(ctx context.Context, p Principal, r Renewal) (Principal, error)
}

// The bounds of CC-42. Sessions are counted by caller and over all callers, and beyond both one
// more is kept for each caller that names the role person at its upgrade.
const (
	sessionsPerCaller = 8
	allSessions       = 24
	leasesPerSession  = 16
	waitingRequests   = 32
	unreadBytes       = 4 << 20
)

const (
	sessionTTL = time.Minute
	defaultTTL = 10 * time.Second
	minTTL     = time.Second
	maxTTL     = time.Minute
	// haltAskTimeout bounds what the policy is asked for a halt or a resume of the computer, which
	// is asked whether or not the session that sent it goes on.
	haltAskTimeout = 5 * time.Second
)

// The reasons Open gives no session.
var (
	ErrForbidden         = errors.New("the policy refuses the caller")
	ErrPolicyUnavailable = errors.New("no decision could be had from the policy")
	ErrLimit             = errors.New("the computer has as many sessions as it allows")
	ErrClosed            = errors.New("the computer is closed")
	ErrRole              = errors.New("the upgrade names no role there is")
	// ErrHalted is why BeginCall lets a call run no command.
	ErrHalted = errors.New("the computer is halted")
)

// Computer is the sessions of one computer and what they share.
type Computer struct {
	authority Authority
	// processes are guest's while the computer is awake.
	processes Processes
	guest     Processes
	store     Store
	wake      func(context.Context) error
	log       *slog.Logger
	// saving is held through a save, and guards saved, the number of the change it holds up to, and
	// sealed, which is true once the computer is closed and saves nothing more.
	saving sync.Mutex
	saved  uint64
	sealed bool
	dirty  chan struct{}
	// id tells this run's process ids from an earlier one's.
	id   string
	made time.Time
	// ctx ends with the computer, and bounds what is asked for no one session.
	ctx    context.Context
	cancel context.CancelFunc

	// mu guards what follows and the sessions. No call that can wait is made while it is held, so no
	// caller's work delays another's halt.
	mu     sync.Mutex
	closed bool
	power  computerv1alpha1.Power
	// departed is true from Depart to Wake.
	departed bool
	// roused is closed once the guest runs after a sleep, and woken once the computer is awake for
	// every call. Each sleep has its own.
	roused, woken chan struct{}
	generation    uint64
	sessions      map[*Session]struct{}
	haltedBy      computerv1alpha1.Role
	last          uint64
	procs         map[string]*process
	calls         map[*baseCall]struct{}
	// unnamed counts each caller's media connections that have named no session yet.
	unnamed map[caller]int
	// lingering are the sessions that are over whose control connection is not closed yet, the
	// longest over first.
	lingering []*Session
	// The bounds of the connections, which are constants but in a test.
	uncountedPerCaller, allUncounted int
	openTimeout, flushTimeout        time.Duration
	// arrivals numbers the halts of the computer as they arrive, and lastHalt is the highest number
	// of one that was done, so that no Resume undoes a halt that came after it.
	arrivals uint64
	lastHalt uint64
	// changes numbers the changes of what is saved.
	changes uint64
	// on is what devices are turned on, or nil, and person whether a person has them.
	on     *turnedOn
	person personHold
	// resized is the generation the screen last had another size from.
	resized uint64
	// cameUp is closed when a device comes up, and made anew.
	cameUp chan struct{}
}

// NewComputer makes the sessions' side of a computer, taking up what store holds of it. It sleeps until
// Wake is called. wake wakes the computer for an Acquire, with a call of Wake on the way. The caller
// closes it.
func NewComputer(authority Authority, guest Processes, store Store, wake func(context.Context) error, log *slog.Logger) (*Computer, error) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Computer{
		authority: authority, guest: guest, store: store, wake: wake, log: log, dirty: make(chan struct{}, 1), id: rand.Text()[:8], ctx: ctx, cancel: cancel,
		made: time.Now(), power: asleep, roused: make(chan struct{}), woken: make(chan struct{}), generation: 1, sessions: map[*Session]struct{}{}, procs: map[string]*process{}, calls: map[*baseCall]struct{}{},
		cameUp: make(chan struct{}), unnamed: map[caller]int{}, uncountedPerCaller: uncountedPerCaller, allUncounted: allUncounted,
		openTimeout: openTimeout, flushTimeout: flushTimeout,
	}
	c.processes = whileAwake{Processes: guest, c: c}
	if err := c.restore(); err != nil {
		cancel()
		return nil, err
	}
	go c.save()
	return c, nil
}

// Close ends every session, and with it what its leases held. It returns once what is being ended
// has ended, or when the guest did not do that in closeTimeout, and touches the store no more. What it
// ends of a computer that sleeps is ended by the one that takes up the store, when it wakes.
func (c *Computer) Close() {
	c.mu.Lock()
	c.closed = true
	for _, s := range slices.Collect(maps.Keys(c.sessions)) {
		c.end(s, computerv1alpha1.SessionEndReason_SESSION_END_REASON_COMPUTER_GONE)
	}
	var stops []<-chan struct{}
	for _, p := range c.procs {
		if p.stopped != nil && c.power != asleep {
			stops = append(stops, p.stopped)
		}
	}
	// What the sessions held down is let go.
	if c.on != nil {
		for _, d := range c.on.each {
			if d.settling != nil {
				stops = append(stops, d.settling)
			}
		}
	}
	c.mu.Unlock()
	defer c.cancel()
	defer c.seal()
	expired := time.After(closeTimeout)
	for _, stopped := range stops {
		select {
		case <-stopped:
		case <-expired:
			return
		}
	}
}

// Open opens a session for p, which ctx bounds the asking for. role is the one the upgrade names,
// or unspecified when it names none.
func (c *Computer) Open(ctx context.Context, p Principal, role computerv1alpha1.Role) (*Session, error) {
	if p.Name == "" {
		return nil, ErrForbidden
	}
	asks := []Ask{{Action: computerapi.ActionDescribe}}
	if role != computerv1alpha1.Role_ROLE_UNSPECIFIED {
		if !validRole(role) {
			return nil, ErrRole
		}
		asks = append(asks, Ask{Action: computerapi.ActionRoleAssume, Role: role})
	}
	switch c.decide(ctx, p, asks...) {
	case Allow:
	case Unavailable:
		return nil, ErrPolicyUnavailable
	case Refuse:
		return nil, ErrForbidden
	}
	return c.admit(p, role)
}

// admit adds a session of p where there is room for it. It is called once everything the upgrade
// needs was allowed, so that no refused upgrade replaces a session.
func (c *Computer) admit(p Principal, role computerv1alpha1.Role) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	own, all := 0, 0
	var kept *Session
	for s := range c.sessions {
		same := s.principal.caller() == p.caller()
		switch {
		case !s.kept:
			all++
			if same {
				own++
			}
		case same:
			kept = s
		}
	}
	full := own >= sessionsPerCaller || all >= allSessions
	if full && role != rolePerson {
		return nil, ErrLimit
	}
	if full && kept != nil {
		c.end(kept, computerv1alpha1.SessionEndReason_SESSION_END_REASON_REPLACED)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		c: c, id: rand.Text(), mediaToken: rand.Text(), kept: full, role: role, named: role, principal: p, nonce: rand.Text(),
		epoch: 1, until: time.Now().Add(sessionTTL), leases: map[string]*lease{}, procs: map[string]*process{}, sequences: map[string]uint64{},
		acts: map[string]*action{}, seen: observations{present: 1, solid: 1},
		requests: make(chan queued, waitingRequests), halting: make(chan struct{}, waitingRequests),
		waiting: map[uint64]bool{}, ready: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
	}
	s.timer = time.AfterFunc(sessionTTL, s.expire)
	c.sessions[s] = struct{}{}
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Welcome{Welcome: s.welcome()}}, "")
	go s.work()
	return s, nil
}

// decide answers the worst of the policy's decisions.
func (c *Computer) decide(ctx context.Context, p Principal, asks ...Ask) Decision {
	return c.decideOnce(ctx, p, map[Ask]Decision{}, asks...)
}

// decideOnce is decide with what the policy answered already, which it is not asked again.
func (c *Computer) decideOnce(ctx context.Context, p Principal, known map[Ask]Decision, asks ...Ask) Decision {
	worst := Allow
	for _, a := range asks {
		d, ok := known[a]
		if !ok {
			d = c.authority.Decide(ctx, p, a)
			known[a] = d
		}
		switch d {
		case Refuse:
			return Refuse
		case Unavailable:
			worst = Unavailable
		case Allow:
		}
	}
	return worst
}

// Description is what describe answers of the sessions: the computer's id, its state, and
// session/v1alpha1 and process/v1alpha1, after base, the capabilities of the base calls, and then the
// devices (CC-7). onHost says that who asks is on this host, on the Unix binding. It wakes no computer
// and keeps none awake (CC-8).
func (c *Computer) Description(id string, base []string, onHost bool) *computerv1alpha1.Description {
	c.mu.Lock()
	d := &computerv1alpha1.Description{Id: id, State: c.state()}
	on := c.capabilities(onHost)
	c.mu.Unlock()
	for _, name := range append(slices.Clone(base), computerapi.CapabilitySession) {
		d.Capabilities = append(d.Capabilities, &computerv1alpha1.Capability{Name: name})
	}
	d.Capabilities = append(d.Capabilities, &computerv1alpha1.Capability{
		Name: computerapi.CapabilityProcess,
		Detail: &computerv1alpha1.Capability_Process{
			Process: &computerv1alpha1.ProcessDescription{KeptOutputBytes: c.processes.KeptBytes()},
		},
	})
	d.Capabilities = append(d.Capabilities, on...)
	return d
}

func (c *Computer) nowNS() uint64 { return uint64(time.Since(c.made)) }

func (c *Computer) state() *computerv1alpha1.State {
	return &computerv1alpha1.State{Power: c.power, Generation: c.generation, HaltedBy: c.haltedBy, PersonActive: c.person.active}
}

func (c *Computer) tellState() {
	for s := range c.sessions {
		s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_State{State: c.state()}}, "state")
	}
}

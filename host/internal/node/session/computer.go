// Package session serves the sessions of one computer by the Computer contract, version v1alpha1,
// as message values: what carries them is a binding's. docs/architecture/computer.md states the
// rules, and the CC tags here are its requirements.
package session

import (
	"context"
	"crypto/rand"
	"errors"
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

// The bounds of CC-42, and how they are shared out so that no caller keeps a person from the
// computer: each is counted by caller, and a part is for persons alone.
const (
	sessionsPerCaller = 8
	sharedSessions    = 24
	personSessions    = 8
	leasesPerSession  = 16
	waitingRequests   = 32
	unreadBytes       = 4 << 20
)

const (
	sessionTTL = time.Minute
	defaultTTL = 10 * time.Second
	minTTL     = time.Second
	maxTTL     = time.Minute
)

// The reasons Open gives no session.
var (
	ErrForbidden         = errors.New("the policy refuses the caller")
	ErrPolicyUnavailable = errors.New("no decision could be had from the policy")
	ErrLimit             = errors.New("the computer has as many sessions as it allows")
	ErrClosed            = errors.New("the computer is closed")
)

// Computer is the sessions of one computer and what they share.
type Computer struct {
	authority Authority
	processes Processes
	// id tells this run's process ids from an earlier one's.
	id string
	// ctx ends with the computer, and bounds what is asked of processes for no one session.
	ctx    context.Context
	cancel context.CancelFunc
	made   time.Time

	// mu guards what follows and the sessions. No call that can wait is made while it is held, so no
	// caller's work delays another's halt.
	mu       sync.Mutex
	closed   bool
	sessions map[*Session]struct{}
	haltedBy computerv1alpha1.Role
	last     uint64
	procs    map[string]*process
}

// NewComputer makes the sessions' side of a computer. The caller closes it.
func NewComputer(authority Authority, processes Processes) *Computer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Computer{
		authority: authority, processes: processes, id: rand.Text()[:8], ctx: ctx, cancel: cancel,
		made: time.Now(), sessions: map[*Session]struct{}{}, procs: map[string]*process{},
	}
}

// Close ends every session, and with it what its leases held.
func (c *Computer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, s := range slices.Collect(maps.Keys(c.sessions)) {
		c.end(s)
	}
	c.cancel()
}

// Open opens a session for p, which ctx bounds the asking for.
func (c *Computer) Open(ctx context.Context, p Principal) (*Session, error) {
	switch c.authority.Decide(ctx, p, Ask{Action: computerapi.ActionDescribe}) {
	case Allow:
	case Unavailable:
		return nil, ErrPolicyUnavailable
	case Refuse:
		return nil, ErrForbidden
	}
	s, err := c.admit(p, false)
	// A person's share is only for a caller nobody acts for, whom the policy makes a person.
	if errors.Is(err, errSharedFull) && p.Actor == "" &&
		c.authority.Decide(ctx, p, Ask{Action: computerapi.ActionRoleAssume, Role: rolePerson}) == Allow {
		s, err = c.admit(p, true)
	}
	if errors.Is(err, errSharedFull) {
		return nil, ErrLimit
	}
	return s, err
}

var errSharedFull = errors.New("the shared sessions are taken")

// admit adds a session of p where there is room for it.
func (c *Computer) admit(p Principal, asPerson bool) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	own, shared, persons := 0, 0, 0
	for s := range c.sessions {
		if s.principal.caller() == p.caller() {
			own++
		}
		if s.asPerson {
			persons++
		} else {
			shared++
		}
	}
	switch {
	case own >= sessionsPerCaller:
		return nil, ErrLimit
	case !asPerson && shared >= sharedSessions:
		return nil, errSharedFull
	case asPerson && persons >= personSessions:
		return nil, ErrLimit
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		c: c, id: rand.Text(), mediaToken: rand.Text(), asPerson: asPerson, principal: p, nonce: rand.Text(),
		epoch: 1, until: time.Now().Add(sessionTTL), leases: map[string]*lease{}, procs: map[string]*process{}, sequences: map[string]uint64{},
		requests: make(chan queued, waitingRequests), ready: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
	}
	s.timer = time.AfterFunc(sessionTTL, s.expire)
	c.sessions[s] = struct{}{}
	s.push(&computerv1alpha1.ControlMessage{Message: &computerv1alpha1.ControlMessage_Welcome{Welcome: s.welcome()}}, "")
	go s.work()
	return s, nil
}

func (c *Computer) nowNS() uint64 { return uint64(time.Since(c.made)) }

func (c *Computer) state() *computerv1alpha1.State {
	return &computerv1alpha1.State{Power: computerv1alpha1.Power_POWER_RUNNING, Generation: 1, HaltedBy: c.haltedBy}
}

func (c *Computer) tellState() {
	for s := range c.sessions {
		s.event(ofComputer, false, &computerv1alpha1.ControlEvent{Event: &computerv1alpha1.ControlEvent_State{State: c.state()}}, "state")
	}
}

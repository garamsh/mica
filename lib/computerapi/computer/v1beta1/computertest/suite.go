// Package computertest is the conformance suite of the Computer contract, version v1beta1. It
// reaches a computer only as a client does, so it runs against the fake computer, the node API and
// any other computer alike. docs/architecture/computer.md states the requirements each scenario
// names.
package computertest

import (
	"context"
	"crypto/ecdsa"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/internal/conformance"
	pointerv1beta1 "github.com/garamsh/mica/lib/computerapi/pointer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// T is what a scenario needs of a test; *testing.T is one.
type T = conformance.T

// Credential is a caller's bearer token, and the key it is bound to, if it is bound to one. Or it is
// the Unix socket that is the caller's own, which reaches the computer and is both who calls and what
// they may do.
type Credential struct {
	Token  string
	Key    *ecdsa.PrivateKey
	Socket string
}

// Right is one question of the policy: an action, and the device or the role it is asked for.
type Right struct {
	Action computerapi.Action
	// Device is set for ActionDeviceWatch and ActionDeviceControl, such as "pointer".
	Device string
	// Role is set for ActionRoleAssume.
	Role computerv1beta1.Role
	// Person says that the right is of Person; it is of Agent otherwise.
	Person bool
}

// Config is the computer under test and what the suite may do to it. Its commands are sh, echo,
// cat, seq and sleep. A scenario that needs a field which is not set fails and names it.
type Config struct {
	// Endpoint is the computer's URL, or its Unix socket. Its Socket is not set where the callers have
	// one each.
	Endpoint wire.Endpoint
	// Agent acts through an actor and may do everything but take the role person. OtherAgent is
	// another such caller. Person has no actor and may do everything. Outsider is a caller the
	// policy refuses everything.
	Agent, OtherAgent, Person, Outsider Credential
	// Bound is as Agent, with a token bound to its Key.
	Bound Credential
	// Dir is a directory of the computer the suite may write in; "/tmp" when it is empty.
	Dir string
	// Wait is how long the suite waits for what has to happen; 10 seconds when it is 0.
	Wait time.Duration

	// Revoke takes a right from the caller it is of, and from no other, until restore. Of a caller with
	// a socket of its own it is asked ActionDescribe and ActionRoleAssume alone.
	Revoke func(Right) (restore func())
	// Undecided makes the policy give no decision about a right, and answer the rest, until restore.
	Undecided func(Right) (restore func())
	// Delayed makes the policy keep its answer about a right back until restore.
	Delayed func(Right) (restore func())
	// PolicyDown makes the policy give no decision until restore.
	PolicyDown func() (restore func())
	// Expire makes Agent's token one that has expired. fresh answers the credential Agent has after it.
	Expire func() (fresh func() Credential)
	// EndDevice ends the program of a device, as a crash does.
	EndDevice func(capability string)
	// StallDevice makes the program of a device answer nothing, as one that is stopped, until the
	// computer starts it again.
	StallDevice func(capability string)
	// ClickAt is where a click changes the picture at that pixel each time; typing has to change
	// the picture too.
	ClickAt *pointerv1beta1.Position
	// KnowsCauses says that the computer names the action a frame shows the effect of.
	KnowsCauses bool
}

func (c Config) dir() string {
	if c.Dir == "" {
		return "/tmp"
	}
	return c.Dir
}

func (c Config) wait() time.Duration {
	if c.Wait == 0 {
		return 10 * time.Second
	}
	return c.Wait
}

// Part is a part of the contract a computer may be tested for alone.
type Part string

// The parts.
const (
	// PartBase is the base calls, which are the node API's.
	PartBase Part = "Base"
	// PartSession is describe and the session, and what the two do to the base calls.
	PartSession Part = "Session"
)

// Scenario is one check of the suite.
type Scenario struct {
	Name string
	Part Part
	// Covers are the requirements it looks at.
	Covers []string
	// Needs are the capabilities it uses; a computer without one of them is not asked.
	Needs []string
	// Binding is set where only one of the bindings has what it checks.
	Binding wire.Binding
	// Policy says that it is about tokens, or about a policy that tells one action from another, is late
	// or gives no answer. Callers with a socket of their own have neither, and it is not asked of them.
	Policy bool

	run func(*suite)
}

// Check runs the scenario against the computer of cfg.
func (s Scenario) Check(t T, cfg Config) { s.run(&suite{T: t, Config: cfg}) }

// Applies answers whether the scenario is one for a computer with those capabilities.
func (s Scenario) Applies(cfg Config, capabilities []string) bool {
	binding := wire.BindingWebSocket
	if cfg.Endpoint.Socket != "" || cfg.Agent.Socket != "" {
		binding = wire.BindingUnix
	}
	if s.Binding != 0 && s.Binding != binding || s.Policy && cfg.Agent.Socket != "" {
		return false
	}
	return !slices.ContainsFunc(s.Needs, func(need string) bool { return !slices.Contains(capabilities, need) })
}

// Scenarios answers every scenario of the part.
func Scenarios(part Part) []Scenario {
	return slices.DeleteFunc(slices.Concat(baseScenarios(), sessionScenarios(), actionScenarios(), stopScenarios(), mediaScenarios(), poolScenarios(), processScenarios(), limitScenarios()),
		func(s Scenario) bool { return s.Part != part })
}

// Run checks the computer against the whole contract. A scenario for a capability the computer does
// not have is skipped by name.
func Run(t *testing.T, cfg Config) {
	names := (&suite{T: t, Config: cfg}).capabilities()
	for _, part := range []Part{PartBase, PartSession} {
		run(t, cfg, part, names)
	}
}

// RunBase checks a computer that serves only the base calls.
func RunBase(t *testing.T, cfg Config) {
	run(t, cfg, PartBase, nil)
}

func run(t *testing.T, cfg Config, part Part, capabilities []string) {
	for _, s := range Scenarios(part) {
		t.Run(string(part)+"/"+s.Name, func(t *testing.T) {
			if !s.Applies(cfg, capabilities) {
				t.Skipf("the computer or its callers do not have what it needs: capabilities %v, a policy %t", s.Needs, s.Policy)
			}
			s.Check(t, cfg)
		})
	}
}

type suite struct {
	T
	Config
}

func (s *suite) need(set bool, field string) {
	s.Helper()
	require.True(s, set, "Config.%s is not set, and the scenario needs it", field)
}

// eventually waits for what until.
func (s *suite) eventually(what string, until func() bool) {
	s.Helper()
	deadline := time.Now().Add(s.wait())
	for !until() {
		require.True(s, time.Now().Before(deadline), "waited %s for %s", s.wait(), what)
		s.sleep(2 * time.Millisecond)
	}
}

func (s *suite) sleep(d time.Duration) {
	ctx, cancel := context.WithTimeout(s.Context(), d)
	defer cancel()
	<-ctx.Done()
}

// What scenarios need, by the device they are about.
var (
	needsKeyboard   = []string{computerapi.CapabilityKeyboard}
	needsPointer    = []string{computerapi.CapabilityPointer, computerapi.CapabilityMonitor}
	needsMonitor    = []string{computerapi.CapabilityMonitor}
	needsMicrophone = []string{computerapi.CapabilityMicrophone}
	needsProcess    = []string{computerapi.CapabilityProcess}
)

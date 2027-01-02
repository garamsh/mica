package computerfake_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computerfake"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/computerapi/internal/conformance"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// policy is what the suite's callers may do: an outsider nothing, and a caller with an actor all but
// take the role person.
type policy struct {
	mu   sync.Mutex
	down bool
	// revoked and undecided are what the agent "alice" with the actor "bot", or the person "alice", may
	// not do and is given no answer for; delayed is what the answer waits for.
	revoked, undecided []computertest.Right
	delayed            map[computertest.Right]chan struct{}
}

func (p *policy) decide(a computerfake.Ask) computerfake.Decision {
	asked := computertest.Right{Action: a.Action, Device: a.Device, Role: a.Role, Person: a.Caller.Actor == ""}
	p.mu.Lock()
	wait := p.delayed[asked]
	p.mu.Unlock()
	if wait != nil && (a.Caller.Actor == "" || a.Caller.Actor == "bot") {
		<-wait
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.down:
		return computerfake.Unavailable
	case a.Caller.Name == "outsider":
		return computerfake.Refuse
	case a.Action == computerapi.ActionRoleAssume && a.Role == computerv1alpha1.Role_ROLE_PERSON && a.Caller.Actor != "":
		return computerfake.Refuse
	case a.Caller.Actor != "" && a.Caller.Actor != "bot":
		return computerfake.Allow
	}
	switch {
	case slices.Contains(p.revoked, asked):
		return computerfake.Refuse
	case slices.Contains(p.undecided, asked):
		return computerfake.Unavailable
	}
	return computerfake.Allow
}

// delay keeps the answer about a right back until what it answers is called.
func (p *policy) delay(r computertest.Right) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	wait := make(chan struct{})
	p.delayed = map[computertest.Right]chan struct{}{r: wait}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.delayed = nil
		close(wait)
	})
}

// change changes the policy, and answers what puts it back.
func (p *policy) change(to func()) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	down, revoked, undecided := p.down, p.revoked, p.undecided
	to()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.down, p.revoked, p.undecided = down, revoked, undecided
	}
}

// serve makes a fake computer of its own and what the suite needs to know of it.
func serve(t *testing.T, onSocket bool, s computertest.Scenario, broken ...computerfake.Fault) computertest.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	thumbprint, err := dpop.Thumbprint(&key.PublicKey)
	require.NoError(t, err)
	p := &policy{}
	options := computerfake.Options{
		Callers: map[string]computerfake.Caller{
			"agent":    {Name: "alice", Actor: "bot"},
			"other":    {Name: "alice", Actor: "other-bot"},
			"person":   {Name: "alice"},
			"outsider": {Name: "outsider"},
			"bound":    {Name: "alice", Actor: "bound-bot", KeyThumbprint: thumbprint},
		},
		Policy: p.decide,
	}
	if s.Name == "SessionNotRenewed" {
		// The scenario waits as long as Welcome says.
		options.SessionTTL = 2 * time.Second
	}
	c := computerfake.New(options)
	t.Cleanup(c.Close)
	if s.Name == "Unchanged" {
		c.DrawLate()
	}
	for _, f := range broken {
		c.Break(f)
	}
	srv := httptest.NewUnstartedServer(http.StripPrefix("/computer", c))
	cfg := computertest.Config{
		Agent: computertest.Credential{Token: "agent"}, OtherAgent: computertest.Credential{Token: "other"},
		Person: computertest.Credential{Token: "person"}, Outsider: computertest.Credential{Token: "outsider"},
		Bound: computertest.Credential{Token: "bound", Key: key},
		Revoke: func(r computertest.Right) func() {
			return p.change(func() { p.revoked = append(slices.Clone(p.revoked), r) })
		},
		Undecided: func(r computertest.Right) func() {
			return p.change(func() { p.undecided = append(slices.Clone(p.undecided), r) })
		},
		Delayed:    p.delay,
		PolicyDown: func() func() { return p.change(func() { p.down = true }) },
		Expire: func() func() computertest.Credential {
			c.SetExpired("agent", true)
			return func() computertest.Credential {
				c.SetExpired("agent", false)
				return computertest.Credential{Token: "agent"}
			}
		},
		EndDevice:   c.EndDevice,
		StallDevice: c.StallDevice,
		ClickAt:     &pointerv1alpha1.Position{X: 20, Y: 40},
		KnowsCauses: true,
	}
	if len(broken) > 0 {
		cfg.Wait = 2 * time.Second
	}
	if onSocket {
		srv.Listener.Close()
		path := filepath.Join(t.TempDir(), "computer.sock")
		srv.Listener, err = net.Listen("unix", path)
		require.NoError(t, err)
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		cfg.Endpoint = wire.Endpoint{URL: "http://computer/computer", Socket: path}
	} else {
		srv.EnableHTTP2 = true
		srv.StartTLS()
		cfg.Endpoint = wire.Endpoint{URL: srv.URL + "/computer", TLS: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	}
	t.Cleanup(srv.Close)
	t.Cleanup(c.Close)
	return cfg
}

func scenarios() []computertest.Scenario {
	return slices.Concat(computertest.Scenarios(computertest.PartBase), computertest.Scenarios(computertest.PartSession))
}

func each(t *testing.T, run func(t *testing.T, onSocket bool, s computertest.Scenario)) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		for _, s := range scenarios() {
			t.Run(name+"/"+s.Name, func(t *testing.T) {
				t.Parallel()
				run(t, onSocket, s)
			})
		}
	}
}

func applies(cfg computertest.Config, s computertest.Scenario) bool {
	return s.Applies(cfg, slices.Concat(s.Needs))
}

func TestTheFakePassesTheSuite(t *testing.T) {
	each(t, func(t *testing.T, onSocket bool, s computertest.Scenario) {
		cfg := serve(t, onSocket, s)
		if !applies(cfg, s) {
			t.Skip("the other binding has what it checks")
		}
		s.Check(t, cfg)
	})
}

// scenariosThatFail are the scenarios made to find each fault, by name with a space between.
var scenariosThatFail = map[string]string{
	"a lease never ends":                     "LeaseExpiry",
	"a wake keeps the generation":            "SleepAndWake",
	"a key is done again":                    "Key",
	"a late action is done":                  "Expiry",
	"a stale observation is taken":           "Observation",
	"a position needs no observation":        "Observation",
	"an unknown field is ignored":            "UnknownFields",
	"the last client wins":                   "FirstHolderKeeps",
	"a person does not take over":            "PersonTakesOver",
	"keys stay held":                         "LeaseRelease",
	"a halt keeps the epoch":                 "SessionHalt",
	"a halt leaves exec":                     "ComputerHaltOfBaseCalls",
	"an agent resumes a person's halt":       "ComputerHaltByAPerson",
	"a renewal asks nobody":                  "RightRevoked SessionRightRevoked",
	"the role is not asked for":              "Roles",
	"a held slot is written":                 "SlotsAreGivenBack",
	"the pool can be written":                "PoolIsSealed",
	"new readers keep the pool":              "ReaderRemoved",
	"a queue grows":                          "Busy",
	"a start under one key is done twice":    "ProcessStart",
	"another caller's process is shown":      "ProcessOfAnotherCaller",
	"input is written twice":                 "ProcessInput",
	"an action ends twice":                   "OneEnd",
	"the guest's word is told as the host's": "OneEnd",
	"a bound token needs no proof":           "BoundToken",
	"a proof is taken twice":                 "BoundToken",

	"the end of a device keeps the generation":                "DeviceEnds",
	"a halt leaves a detached process":                        "ComputerHaltOfDetachedProcesses",
	"an old observation is forgotten":                         "ObservationHolds",
	"a session needs no renewal":                              "SessionNotRenewed",
	"an expired credential is taken":                          "CredentialExpired",
	"a session takes both roles":                              "OneRole",
	"nothing is bounded":                                      "RequestLimit SessionLimit LeaseLimit ProcessLimit PoolLimit ClientThatDoesNotRead",
	"a browser's page is let in":                              "Origin",
	"new media begins anywhere":                               "MediaAgain",
	"no room is kept for a person":                            "RoomForAPerson PoolLimit",
	"the end of any lease lets go":                            "LeaseOfTheOtherRole",
	"a silent device's action is cancelled":                   "HaltOfASilentDevice",
	"a session is ended untold":                               "SessionNotRenewed",
	"what a still person holds stays held":                    "PersonIsStill",
	"a session's halt stops other sessions":                   "HaltOfAnotherSession",
	"the kept place is not given anew":                        "RoomForAPerson",
	"closed pools are free":                                   "PoolsThatClosed",
	"a refused upgrade ends the kept session":                 "RoomForAPerson",
	"a resume asks for no role":                               "ComputerHaltByAPerson",
	"a person's later halt is not theirs":                     "ComputerHaltByAPerson",
	"a halted computer starts processes":                      "ComputerHaltOfDetachedProcesses",
	"a start from before a halt is done":                      "SessionHalt",
	"input is taken under a halt":                             "SessionHalt HaltOfAPersonsProcess",
	"signals are taken under a halt":                          "SessionHalt HaltOfAPersonsProcess",
	"a halt ends a person's process":                          "HaltOfAPersonsProcess",
	"the computer's resume ends a session's halt":             "ComputerHalt",
	"a sleep ends a halt":                                     "HaltOutlivesSleep",
	"a halt is not asked for":                                 "RightOfEachRequest",
	"a resume is not asked for":                               "RightOfEachRequest",
	"processes are not asked for":                             "RightOfEachRequest",
	"a renewal asks for no role":                              "RoleRevoked",
	"no answer hides a refusal":                               "RefusalBesideNoAnswer",
	"another caller's output is read":                         "ProcessOfAnotherCaller",
	"another caller's process takes input":                    "ProcessOfAnotherCaller",
	"an expired lease leaves its process":                     "ProcessEndOfLife",
	"media goes on with an expired credential":                "CredentialExpiredOnMedia",
	"a signal needs no lease":                                 "ProcessSignal",
	"a message has no bound":                                  "Bounds",
	"a media connection opens with any length":                "Bounds",
	"one caller's processes fill the computer":                "ProcessLimit",
	"agents' processes take a person's room":                  "ProcessLimit",
	"a renewal forgets the role the upgrade named":            "NamedRoleRevoked",
	"input from before a halt is taken":                       "SessionHalt",
	"output is read with no lease":                            "ProcessesNeedALease",
	"input needs no lease":                                    "ProcessesNeedALease",
	"processes are listed with no lease":                      "ProcessesNeedALease",
	"a wake forgets whom a halt ends":                         "HaltOfASleepingComputer",
	"a sleeping computer's process ends at once":              "HaltOfASleepingComputer",
	"the kept session ends before the role is allowed":        "RoomForAPerson",
	"a pool of an expired lease is free":                      "PoolOfAnExpiredLease",
	"a caller has three pools":                                "PoolLimit",
	"kept pools have no bound in a minute":                    "KeptPoolsHaveABound",
	"a halt waits for the request before it":                  "HaltPastAWaitingRequest",
	"a resume undoes a later halt":                            "ResumeBeforeAnotherHalt",
	"a halt ends what a session only attached to":             "SessionHaltOfAttachedProcesses",
	"a halt leaves what a session took over":                  "SessionHaltOfAttachedProcesses",
	"a caller's processes of both roles are counted together": "ProcessLimitOfEachRole",
	"a session's resume undoes a later halt":                  "SessionResumeBeforeAnotherHalt",
	"a resume overtakes the halt before it":                   "ResumeAfterItsHalt",
	"a session counts only once it is open":                   "SessionLimit",
	"a sleeping computer starts a process":                    "ProcessesOverASleep",
	"an acquire does not wake the computer":                   "ProcessesOverASleep",
	"a bound token is taken as a bearer token":                "BoundToken",
	"a proof is taken for any host":                           "BoundTokenElsewhere",
	"the pointer needs a frame":                               "TreeForThePointer",
}

func TestABrokenFakeFailsTheSuite(t *testing.T) {
	for name, fault := range computerfake.Faults() {
		require.Contains(t, scenariosThatFail, name, "no scenario is named for the fault")
		for scenario := range strings.FieldsSeq(scenariosThatFail[name]) {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				i := slices.IndexFunc(scenarios(), func(s computertest.Scenario) bool {
					return s.Name == scenario && s.Part == computertest.PartSession
				})
				require.GreaterOrEqual(t, i, 0, "there is no such scenario")
				failures := conformance.Record(t.Context(), func(r conformance.T) {
					scenarios()[i].Check(r, serve(t, scenarios()[i].Binding != wire.BindingWebSocket, scenarios()[i], fault))
				})
				require.NotEmpty(t, failures, "the suite passes a computer with the fault")
				t.Log(failures[0])
			})
		}
	}
}

// Requirements no client can see broken from outside, with why.
var notSeen = map[string]string{
	"CC-13": "whether a computer goes to sleep by itself depends on a rule of its owner's",
	"CC-48": "where a picture was encoded does not show in it",
}

func TestEveryRequirementHasAScenario(t *testing.T) {
	doc, err := os.ReadFile("../../../../../docs/architecture/computer.md")
	require.NoError(t, err)
	var stated, covered []string
	for _, m := range regexp.MustCompile(`\*\*\[(CC-\d+)\]`).FindAllStringSubmatch(string(doc), -1) {
		stated = append(stated, m[1])
	}
	for _, s := range scenarios() {
		covered = append(covered, s.Covers...)
	}
	for tag := range notSeen {
		covered = append(covered, tag)
	}
	slices.Sort(stated)
	slices.Sort(covered)
	assert.Equal(t, stated, slices.Compact(covered))
}

func TestAComputerWithoutDevicesPassesTheSuite(t *testing.T) {
	c := computerfake.New(computerfake.Options{
		Callers: map[string]computerfake.Caller{"agent": {Name: "alice", Actor: "bot"}, "person": {Name: "alice"}},
		Without: []string{computerapi.CapabilityMonitor, computerapi.CapabilitySpeaker},
	})
	defer c.Close()
	srv := httptest.NewServer(c)
	defer srv.Close()
	cfg := computertest.Config{Endpoint: wire.Endpoint{URL: srv.URL}, Agent: computertest.Credential{Token: "agent"}, Person: computertest.Credential{Token: "person"}}
	for _, s := range scenarios() {
		if s.Name == "UnsupportedCapability" {
			s.Check(t, cfg)
		}
	}
}

func TestAHaltOutlivesItsSession(t *testing.T) {
	asked, answer := make(chan struct{}), make(chan struct{})
	c := computerfake.New(computerfake.Options{
		Callers:    map[string]computerfake.Caller{"person": {Name: "alice"}},
		SessionTTL: 100 * time.Millisecond,
		Policy: func(a computerfake.Ask) computerfake.Decision {
			if a.Action == computerapi.ActionHalt {
				close(asked)
				<-answer
			}
			return computerfake.Allow
		},
	})
	defer c.Close()
	srv := httptest.NewServer(c)
	defer srv.Close()
	at := wire.Endpoint{URL: srv.URL}
	conn, err := at.Dial(t.Context(), computerapi.PathControl, http.Header{"Authorization": {"Bearer person"}}, wire.MaxControl)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.Send(&computerv1alpha1.ControlRequest{Id: 1, Request: &computerv1alpha1.ControlRequest_Halt{Halt: &computerv1alpha1.Halt{
		Scope: computerv1alpha1.Scope_SCOPE_COMPUTER, Role: computerv1alpha1.Role_ROLE_PERSON,
	}}}))
	<-asked
	for ended := false; !ended; {
		m := &computerv1alpha1.ControlMessage{}
		_, err := conn.Receive(m)
		require.NoError(t, err)
		ended = m.GetEvent().GetSessionEnded() != nil
	}
	close(answer)
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, at.Path(computerapi.PathDescribe), nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer person")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		d := &computerv1alpha1.Description{}
		require.NoError(t, protojson.Unmarshal(body, d))
		return d.GetState().GetHaltedBy() == computerv1alpha1.Role_ROLE_PERSON
	}, 5*time.Second, 20*time.Millisecond)
}

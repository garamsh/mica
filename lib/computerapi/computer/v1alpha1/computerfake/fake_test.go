package computerfake_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computerfake"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/internal/conformance"
	"github.com/garamsh/mica/lib/computerapi/internal/dpop"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// policy is what the suite's callers may do: an outsider nothing, and a caller with an actor all but
// take the role person.
type policy struct {
	mu      sync.Mutex
	down    bool
	revoked string
}

func (p *policy) decide(a computerfake.Ask) computerfake.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.down:
		return computerfake.Unavailable
	case a.Caller.Name == "outsider":
		return computerfake.Refuse
	case a.Action == computerapi.ActionRoleAssume && a.Role == computerv1alpha1.Role_ROLE_PERSON && a.Caller.Actor != "":
		return computerfake.Refuse
	case a.Action == computerapi.ActionDescribe && p.revoked == computerapi.CapabilitySession && a.Caller.Actor != "":
		return computerfake.Refuse
	case a.Device != "" && strings.HasPrefix(p.revoked, a.Device+"/") && a.Caller.Actor != "":
		return computerfake.Refuse
	}
	return computerfake.Allow
}

func (p *policy) set(down bool, revoked string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down, p.revoked = down, revoked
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
	for _, f := range broken {
		c.Break(f)
	}
	srv := httptest.NewUnstartedServer(http.StripPrefix("/computer", c))
	cfg := computertest.Config{
		Agent: computertest.Credential{Token: "agent"}, OtherAgent: computertest.Credential{Token: "other"},
		Person: computertest.Credential{Token: "person"}, Outsider: computertest.Credential{Token: "outsider"},
		Bound:       computertest.Credential{Token: "bound", Key: key},
		Revoke:      func(capability string) func() { p.set(false, capability); return func() { p.set(false, "") } },
		PolicyDown:  func() func() { p.set(true, ""); return func() { p.set(false, "") } },
		Expire:      func() func() { c.SetExpired("agent", true); return func() { c.SetExpired("agent", false) } },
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

	"the end of a device keeps the generation": "DeviceEnds",
	"a halt leaves a detached process":         "ComputerHaltOfDetachedProcesses",
	"an old observation is forgotten":          "ObservationHolds",
	"a session needs no renewal":               "SessionNotRenewed",
	"an expired credential is taken":           "CredentialExpired",
	"a session takes both roles":               "OneRole",
	"nothing is bounded":                       "SessionLimit LeaseLimit ProcessLimit PoolLimit ClientThatDoesNotRead",
	"a browser's page is let in":               "Origin",
	"new media begins anywhere":                "MediaAgain",
	"no room is kept for a person":             "RoomForAPerson PoolLimit",
	"the end of any lease lets go":             "LeaseOfTheOtherRole",
	"a silent device's action is cancelled":    "HaltOfASilentDevice",
	"a session is ended untold":                "SessionNotRenewed",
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
					scenarios()[i].Check(r, serve(t, true, scenarios()[i], fault))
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

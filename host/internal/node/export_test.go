package node

import (
	"net/http"
	"testing"

	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// TestSandbox is the one Sandbox of NewTestComputer.
var TestSandbox = testSandbox

// NewTestComputer answers a Shim that runs TestSandbox, for the tests that serve it from outside the
// package, and what reads its Pod.
func NewTestComputer(t *testing.T) (*Shim, PodReader) {
	t.Helper()
	_, shim := newComputer(t)
	return shim, cleanPods()
}

// SuitePolicy is what the suite's callers may do, each of which its Authorize knows as alice, by the
// actors bot-1 and bot-2 and by herself, and as outsider.
type SuitePolicy struct{ suitePolicy }

// Config is the suite's of a computer at endpoint, but for its credentials.
func (p *SuitePolicy) Config(endpoint wire.Endpoint) computertest.Config {
	cfg := p.config(endpoint)
	cfg.Agent, cfg.OtherAgent, cfg.Person, cfg.Outsider = computertest.Credential{}, computertest.Credential{}, computertest.Credential{}, computertest.Credential{}
	return cfg
}

// DeskDevices are the devices of a computer of NewTestAPI that has some.
var DeskDevices = deskDevices

// CheckSessions is checkSessions.
var CheckSessions = checkSessions

// NewTestAPI answers the node API of a computer with sessions, TestSandbox, whose callers guard knows.
// With a desk it has DeskDevices, and give sets what the suite does to them.
func NewTestAPI(t *testing.T, guard socketGuard, desk bool) (api http.Handler, give func(*computertest.Config)) {
	t.Helper()
	if desk {
		s := newDeskComputer(t, guard)
		return s.api, s.give
	}
	s, shim := newComputer(t)
	s.guard = guard
	s.serve(t, shim, true)
	return s.api, func(*computertest.Config) {}
}

package node

import (
	"testing"

	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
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

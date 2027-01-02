package session

import (
	"context"
	"sync"

	"github.com/garamsh/mica/lib/computerapi"
)

// baseCall is an exec or a terminal of the computer that runs a command.
type baseCall struct {
	principal Principal
	stop      func()
}

// BeginCall counts an exec or a terminal of p among the computer's until the func it answers is
// called, so that a halt of the computer ends it by calling stop when it is an agent's (CC-27).
// While the computer is halted an agent's is ErrHalted, and no command may be run for it.
func (c *Computer) BeginCall(ctx context.Context, p Principal, stop func()) (end func(), err error) {
	call := &baseCall{principal: p, stop: stop}
	end = func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.calls, call)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	// Counted before the policy is asked, so that a halt from here on ends it.
	c.calls[call] = struct{}{}
	halted := c.haltedBy != 0
	c.mu.Unlock()
	if halted && !c.isPerson(ctx, p) {
		end()
		return nil, ErrHalted
	}
	return sync.OnceFunc(end), nil
}

// isPerson answers what a base call counts as where the computer is halted, since it states no role: a
// person's when the policy grants p that role, and an agent's otherwise, also when it gives no
// decision (CC-29).
func (c *Computer) isPerson(ctx context.Context, p Principal) bool {
	return p.Actor == "" && c.decide(ctx, p, Ask{Action: computerapi.ActionRoleAssume, Role: rolePerson}) == Allow
}

// haltCall ends a call that ran when the computer was halted, unless it is a person's.
func (c *Computer) haltCall(call *baseCall) {
	ctx, cancel := context.WithTimeout(c.ctx, haltAskTimeout)
	defer cancel()
	if !c.isPerson(ctx, call.principal) {
		call.stop()
	}
}

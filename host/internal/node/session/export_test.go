package session

import "time"

// Expire makes the credentials of the sessions of name acting through actor expired.
func (c *Computer) Expire(name, actor string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.sessions {
		if s.principal.caller() == (caller{name: name, actor: actor}) {
			s.principal.Expires = time.Unix(1, 0)
		}
	}
}

// SetBounds changes the bounds of the connections, before any is served.
func (c *Computer) SetBounds(uncountedPerCaller, allUncounted int, open, flush time.Duration) {
	c.uncountedPerCaller, c.allUncounted, c.openTimeout, c.flushTimeout = uncountedPerCaller, allUncounted, open, flush
}

// MostUnsent answers the most messages a session that goes on has waiting to be sent.
func (c *Computer) MostUnsent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	most := 0
	for s := range c.sessions {
		most = max(most, len(s.outbox))
	}
	return most
}

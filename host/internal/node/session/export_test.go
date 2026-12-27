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
func (c *Computer) SetBounds(openingPerCaller, allOpening int, open, flush time.Duration) {
	c.openingPerCaller, c.allOpening, c.openTimeout, c.flushTimeout = openingPerCaller, allOpening, open, flush
}

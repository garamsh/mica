package nodeauth

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/garamsh/mvmd/host/internal/node"
)

// decider answers one decision; an error is no decision.
type decider interface {
	decide(ctx context.Context, access node.Access) (bool, error)
}

// Authorizer decides each node API call by a decider, an AuthZEN decision
// server or a SubjectAccessReview, within a time budget, keeping decisions
// in a bounded cache; every failure refuses (ADR 0125 item 8).
type Authorizer struct {
	decider decider
	timeout time.Duration
	cache   *decisionCache
}

var _ node.Authorizer = (*Authorizer)(nil)

func newAuthorizer(d decider, timeout time.Duration, cfg DecisionCache) *Authorizer {
	return &Authorizer{decider: d, timeout: timeout, cache: newDecisionCache(*cfg.AllowTTL, *cfg.DenyTTL, cfg.Size)}
}

// Authorize answers whether access is allowed; an error refuses it as
// unavailable. A failure is not cached.
func (a *Authorizer) Authorize(ctx context.Context, access node.Access) (bool, error) {
	key := keyOf(access)
	if allowed, ok := a.cache.get(key); ok {
		return allowed, nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	allowed, err := a.decider.decide(ctx, access)
	if err != nil {
		return false, err
	}
	a.cache.put(key, allowed)
	return allowed, nil
}

// decisionKey is what a decision is cached by: the caller's source, issuer
// and name, the action, and the Sandbox, by uid where the node runs it.
type decisionKey struct {
	source, issuer, name string
	action               string
	namespace, sandbox   string
	uid                  string
}

func keyOf(a node.Access) decisionKey {
	return decisionKey{
		source:    a.Caller.Source,
		issuer:    a.Caller.Issuer,
		name:      a.Caller.Name,
		action:    string(a.Action),
		namespace: a.Resource.Namespace,
		sandbox:   a.Resource.Name,
		uid:       a.Resource.PodUID,
	}
}

// decisionCache keeps up to size decisions, an allow for allowTTL and a
// refusal for denyTTL, the least recently used dropped first.
type decisionCache struct {
	allowTTL, denyTTL time.Duration
	size              int
	now               func() time.Time

	mu      sync.Mutex
	order   *list.List
	entries map[decisionKey]*list.Element
}

type cachedDecision struct {
	key     decisionKey
	allowed bool
	until   time.Time
}

func newDecisionCache(allowTTL, denyTTL time.Duration, size int) *decisionCache {
	return &decisionCache{
		allowTTL: allowTTL, denyTTL: denyTTL, size: size, now: time.Now,
		order: list.New(), entries: map[decisionKey]*list.Element{},
	}
}

func (c *decisionCache) get(key decisionKey) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return false, false
	}
	d := e.Value.(*cachedDecision)
	if !c.now().Before(d.until) {
		c.order.Remove(e)
		delete(c.entries, key)
		return false, false
	}
	c.order.MoveToFront(e)
	return d.allowed, true
}

func (c *decisionCache) put(key decisionKey, allowed bool) {
	ttl := c.denyTTL
	if allowed {
		ttl = c.allowTTL
	}
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d := &cachedDecision{key: key, allowed: allowed, until: c.now().Add(ttl)}
	if e, ok := c.entries[key]; ok {
		e.Value = d
		c.order.MoveToFront(e)
		return
	}
	c.entries[key] = c.order.PushFront(d)
	for c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cachedDecision).key)
	}
}

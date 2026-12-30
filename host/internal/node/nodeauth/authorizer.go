package nodeauth

import (
	"container/list"
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

// decider answers one decision; an error is no decision.
type decider interface {
	decide(ctx context.Context, access node.Access) (bool, error)
}

// labelReader answers a Sandbox's labels, empty when the cluster has none
// of that name.
type labelReader interface {
	SandboxLabels(ctx context.Context, namespace, name string) (map[string]string, error)
}

// Authorizer decides each node API call by a decider, an AuthZEN decision
// server or a SubjectAccessReview, within a time budget, keeping decisions
// in a bounded cache; every failure refuses (ADR 0125 item 8). Given a
// labelReader it reads the labels of each Sandbox the node runs first, and
// a decision is cached by them (ADR 0159).
type Authorizer struct {
	decider decider
	labels  labelReader
	timeout time.Duration
	cache   *decisionCache
}

var _ node.Authorizer = (*Authorizer)(nil)

func newAuthorizer(d decider, labels labelReader, timeout time.Duration, cfg DecisionCache) *Authorizer {
	return &Authorizer{decider: d, labels: labels, timeout: timeout, cache: newDecisionCache(*cfg.AllowTTL, *cfg.DenyTTL, cfg.Size)}
}

// Authorize answers whether access is allowed; an error refuses it as
// unavailable. A failure is not cached. A fresh access is decided past the
// cache, and its decision takes the place of the one kept.
func (a *Authorizer) Authorize(ctx context.Context, access node.Access) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	if a.labels != nil {
		labels, err := a.labelsOf(ctx, access.Resource)
		if err != nil {
			return false, err
		}
		access.Resource.Labels = labels
	}
	key := keyOf(access)
	if !access.Fresh {
		if allowed, ok := a.cache.get(key); ok {
			return allowed, nil
		}
	}
	allowed, err := a.decider.decide(ctx, access)
	if err != nil {
		return false, err
	}
	a.cache.put(key, allowed)
	return allowed, nil
}

// labelsOf answers the labels of the Sandbox r, empty for one the node does
// not run (ADR 0159).
func (a *Authorizer) labelsOf(ctx context.Context, r node.Resource) (map[string]string, error) {
	if r.PodUID == "" {
		return map[string]string{}, nil
	}
	return a.labels.SandboxLabels(ctx, r.Namespace, r.Name)
}

// decisionKey is what a decision is cached by: the caller's source, issuer,
// name, actor, groups and attributes, the action and its guest path, port or device, and the
// Sandbox or the role on it, by uid where the node runs it and by its labels, so a decision
// made on groups or labels since changed is not reused (ADR 0125 item 8, ADR
// 0159). The groups and attributes are what both deciders are given besides
// the name.
type decisionKey struct {
	source, issuer, name string
	actorIssuer, actor   string
	groups, attributes   string
	action               string
	path, port, device   string
	namespace, sandbox   string
	uid                  string
	labels               string
	role                 string
}

func keyOf(a node.Access) decisionKey {
	// A map of strings always encodes, its keys sorted.
	labels, _ := json.Marshal(a.Resource.Labels)
	attributes, _ := json.Marshal(a.Caller.Attributes)
	// The order of a caller's groups decides nothing.
	groups, _ := json.Marshal(slices.Sorted(slices.Values(a.Caller.Groups)))
	return decisionKey{
		labels:      string(labels),
		groups:      string(groups),
		attributes:  string(attributes),
		source:      a.Caller.Source,
		issuer:      a.Caller.Issuer,
		name:        a.Caller.Name,
		actorIssuer: a.Caller.Actor.Issuer,
		actor:       a.Caller.Actor.Subject,
		action:      string(a.Action),
		path:        a.ActionProperties[nodeapi.PropertyPath],
		port:        a.ActionProperties[nodeapi.PropertyPort],
		device:      a.ActionProperties[computerapi.PropertyDevice],
		namespace:   a.Resource.Namespace,
		sandbox:     a.Resource.Name,
		uid:         a.Resource.PodUID,
		role:        a.Resource.Role,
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if ttl <= 0 {
		// An answer that is not kept still takes the place of the one before it.
		if e, ok := c.entries[key]; ok {
			c.order.Remove(e)
			delete(c.entries, key)
		}
		return
	}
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

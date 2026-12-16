// Package egress is mvm-hostd's side of the host's egress gateway, sluice (naru ADR 0081, ADR 0151,
// docs/architecture/naru/egress.md): it keeps the workspace of each Machine of the host and the
// secrets the host's callers give it, sets the gateway's whole table on each change and again after
// the gateway restarts, reads a workspace's CA and reports the gateway's health.
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/sluice/egressapi"
)

// callTimeout bounds one call of the control API.
const callTimeout = 10 * time.Second

// ErrUnknownSecret is a workspace that binds a secret the host has not been given, whose hosts the
// gateway would need for the workspace's CA.
var ErrUnknownSecret = errors.New("the host has not been given the secret")

// Control is the gateway's control API, which *egressapi.Client calls over the gateway's socket.
type Control interface {
	SetTable(ctx context.Context, t egressapi.Table) error
	Health(ctx context.Context) (egressapi.Health, error)
	Authority(ctx context.Context, id string) (string, error)
	Keys(ctx context.Context) ([]egressapi.Key, error)
	Records(ctx context.Context, epoch string, after int64) (egressapi.Records, error)
	Forget(ctx context.Context, epoch string, through int64) error
}

// Workspace is one Machine as the gateway knows it: the id it records the Machine's requests under,
// the source address its connections come from, the hosts it may reach and the placeholders it binds.
type Workspace struct {
	ID       string              `json:"id"`
	Source   netip.Addr          `json:"source"`
	Hosts    []string            `json:"hosts,omitempty"`
	Bindings []egressapi.Binding `json:"bindings,omitempty"`
}

// state is what the file keeps across hostd's restarts: each workspace by its microVM's name, and
// the hosts of each secret a workspace binds, by caller/name. It holds no value.
type state struct {
	Workspaces  map[string]Workspace `json:"workspaces"`
	SecretHosts map[string][]string  `json:"secretHosts"`
}

// Config is what a Gateway is made from.
type Config struct {
	Control Control
	// Listen is the address the gateway listens on, the host's machine gateway.
	Listen netip.Addr
	// Forbidden answers the prefixes no destination may resolve into (ADR 0081 item 3), each masked.
	// It is asked at each table set and each health check, and a change is set at the check; nil
	// gives none.
	Forbidden func() []netip.Prefix
	// File keeps the workspaces and the secrets' hosts across hostd's restarts, mode 0600.
	File string
	// Live answers the IPv4 address of each microVM mvmd holds, by name. Run drops the workspace of
	// a microVM it does not answer, so that no workspace outlives its Machine and passes to the next
	// Machine mvmd gives its address; nil drops none.
	Live func(ctx context.Context) (map[string]netip.Addr, error)
	Log  *slog.Logger
}

// Gateway is the host's egress gateway as hostd holds it. Its secrets' values are in memory only.
type Gateway struct {
	c Config
	// creating serialises the choice of a Machine's address with its create (Serialise).
	creating sync.Mutex

	mu      sync.Mutex
	st      state
	secrets map[egressapi.SecretRef]egressapi.Secret
	// set is whether the gateway took the table last built; healthy whether its last health check
	// answered holding it.
	set, healthy bool
	// forbidden is the Forbidden of the table last built.
	forbidden []netip.Prefix

	// recMu guards ledger, the records kept for orch to read (records.go).
	recMu  sync.Mutex
	ledger ledger
}

// New returns the Gateway the file describes, or an empty one when the file does not exist. It
// sets no table: Run does.
func New(c Config) (*Gateway, error) {
	g := &Gateway{c: c, st: state{Workspaces: map[string]Workspace{}, SecretHosts: map[string][]string{}}, secrets: map[egressapi.SecretRef]egressapi.Secret{}}
	b, err := os.ReadFile(c.File)
	if errors.Is(err, os.ErrNotExist) {
		return g, g.loadLedger()
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &g.st); err != nil {
		return nil, fmt.Errorf("%s: %w", c.File, err)
	}
	if g.st.Workspaces == nil {
		g.st.Workspaces = map[string]Workspace{}
	}
	if g.st.SecretHosts == nil {
		g.st.SecretHosts = map[string][]string{}
	}
	return g, g.loadLedger()
}

// Listen is the address the gateway listens on.
func (g *Gateway) Listen() netip.Addr { return g.c.Listen }

// Serialise runs f alone among the calls of Serialise, so that two creates never choose the same
// address for their Machines.
func (g *Gateway) Serialise(f func() error) error {
	g.creating.Lock()
	defer g.creating.Unlock()
	return f()
}

// Workspace returns the workspace of the microVM name, and false when the gateway holds none.
func (g *Gateway) Workspace(name string) (Workspace, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w, ok := g.st.Workspaces[name]
	return w, ok
}

// Sources returns the source address of every workspace.
func (g *Gateway) Sources() []netip.Addr {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []netip.Addr
	for _, w := range g.st.Workspaces {
		out = append(out, w.Source)
	}
	return out
}

// Put gives the gateway the workspace of the microVM name, in place of any it had, and drops the
// workspace of any other microVM at its source, whose address it now is. It keeps the change only
// when the gateway takes the table. A binding of a secret the host has never been given is
// ErrUnknownSecret, and a table the gateway refuses is its *egressapi.Error; either way nothing
// changes.
func (g *Gateway) Put(ctx context.Context, name string, w Workspace) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range w.Bindings {
		if _, ok := g.st.SecretHosts[b.Secret.String()]; !ok {
			return fmt.Errorf("%w %s", ErrUnknownSecret, b.Secret)
		}
	}
	prev := maps.Clone(g.st.Workspaces)
	g.vacate(name, w.Source)
	g.st.Workspaces[name] = w
	if err := g.commit(ctx); err != nil {
		g.st.Workspaces = prev
		return err
	}
	return nil
}

// Vacate drops the workspace of every microVM but name at addr, which mvmd has given name, so that
// no Machine is taken for another's. Its failure is the gateway's, as Remove's is.
func (g *Gateway) Vacate(ctx context.Context, name string, addr netip.Addr) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.vacate(name, addr) {
		return nil
	}
	return g.commit(ctx)
}

// vacate drops the workspaces at addr of the microVMs other than name, and reports whether it
// dropped one. The caller holds g.mu.
func (g *Gateway) vacate(name string, addr netip.Addr) bool {
	dropped := false
	for other, w := range g.st.Workspaces {
		if other != name && w.Source == addr {
			delete(g.st.Workspaces, other)
			dropped = true
		}
	}
	return dropped
}

// Settle sets the table again when the gateway did not take the last one, as after a Remove it
// refused, so that no workspace of a Machine gone stays on the gateway when another Machine may be
// given its address.
func (g *Gateway) Settle(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.set {
		return nil
	}
	return g.push(ctx)
}

// Remove takes the workspace of the microVM name off the gateway. Its failure is the gateway's:
// hostd no longer holds the workspace, and Settle, Check or the next change sets the table without
// it. One it does not hold is no change, unless the gateway did not take the last table, which is
// then set again, so that a retried Remove reaches the gateway.
func (g *Gateway) Remove(ctx context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.st.Workspaces[name]; !ok {
		if g.set {
			return nil
		}
		return g.push(ctx)
	}
	delete(g.st.Workspaces, name)
	return g.commit(ctx)
}

// Keep drops every workspace whose microVM live does not hold and takes the source of each that it
// does from live, as mvmd reports the microVMs after a restart of hostd.
func (g *Gateway) Keep(live map[string]netip.Addr) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keep(live)
	g.set = false
	return g.save()
}

// keep is Keep's change of the state, and reports whether it changed it. The caller holds g.mu.
func (g *Gateway) keep(live map[string]netip.Addr) bool {
	changed := false
	for name, w := range g.st.Workspaces {
		a, ok := live[name]
		switch {
		case !ok:
			delete(g.st.Workspaces, name)
			changed = true
		case a != w.Source:
			w.Source = a
			g.st.Workspaces[name] = w
			changed = true
		}
	}
	return changed
}

// prune drops the workspaces of the microVMs Config.Live does not answer, with no create choosing an
// address meanwhile, since a create puts its workspace before mvmd holds its microVM. The table is
// set at the check that follows.
func (g *Gateway) prune(ctx context.Context) {
	if g.c.Live == nil {
		return
	}
	g.creating.Lock()
	defer g.creating.Unlock()
	live, err := g.c.Live(ctx)
	if err != nil {
		g.c.Log.Warn("cannot list mvmd's microVMs for the egress gateway's workspaces", "err", err.Error())
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.keep(live) {
		return
	}
	g.set = false
	if err := g.save(); err != nil {
		g.c.Log.Error("cannot keep the egress gateway's workspaces", "err", err.Error())
	}
}

// SetSecrets replaces the secrets the host's callers give the gateway with secrets, whole. The
// table carries a secret only while a workspace binds it; one a workspace binds that secrets no
// longer holds stays with its hosts and no value, so the gateway refuses the requests that need it.
func (g *Gateway) SetSecrets(ctx context.Context, secrets []egressapi.Secret) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	prevSecrets, prevHosts := g.secrets, maps.Clone(g.st.SecretHosts)
	g.secrets = make(map[egressapi.SecretRef]egressapi.Secret, len(secrets))
	for _, s := range secrets {
		g.secrets[s.SecretRef] = s
		g.st.SecretHosts[s.SecretRef.String()] = slices.Clone(s.Hosts)
	}
	if err := g.commit(ctx); err != nil {
		g.secrets, g.st.SecretHosts = prevSecrets, prevHosts
		return err
	}
	return nil
}

// Keys returns the public keys of the private keys the gateway holds, which a secret's value is
// sealed to in single-host mode (naru ADR 0104 item 2).
func (g *Gateway) Keys(ctx context.Context) ([]egressapi.Key, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return g.c.Control.Keys(ctx)
}

// Authority returns the certificate of the CA the gateway made for the workspace id, in PEM, and
// false when it made none, since no destination of the workspace is one a secret it binds goes to.
func (g *Gateway) Authority(ctx context.Context, id string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	pem, err := g.c.Control.Authority(ctx, id)
	var e *egressapi.Error
	if errors.As(err, &e) && e.Status == 404 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return pem, true, nil
}

// Healthy reports whether the gateway answered its last health check holding the table hostd set.
func (g *Gateway) Healthy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.healthy
}

// Run drops the workspaces of the microVMs mvmd no longer holds and checks the gateway's health
// every interval until ctx ends, setting the table again when the gateway holds none, as after its
// restart, did not take the last one, or its forbidden prefixes changed.
func (g *Gateway) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		g.prune(ctx)
		g.Check(ctx)
		if err := g.Collect(ctx); err != nil && ctx.Err() == nil {
			g.c.Log.Warn("cannot take the egress gateway's records", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check is one health check of Run.
func (g *Gateway) Check(ctx context.Context) {
	hctx, cancel := context.WithTimeout(ctx, callTimeout)
	h, err := g.c.Control.Health(hctx)
	cancel()
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.healthy = false
		g.c.Log.Warn("the egress gateway does not answer its health check", "err", err.Error())
		return
	}
	if !h.Table || !g.set || !slices.Equal(g.forbiddenNow(), g.forbidden) {
		if err := g.push(ctx); err != nil {
			g.healthy = false
			g.c.Log.Error("cannot set the egress gateway's table", "err", err.Error())
			return
		}
	}
	g.healthy = true
}

// commit sets the table built from the state and saves the state. The caller holds g.mu.
func (g *Gateway) commit(ctx context.Context) error {
	if err := g.push(ctx); err != nil {
		return err
	}
	if err := g.save(); err != nil {
		// The caller undoes the change, so the gateway's table is set again at the next check.
		g.set = false
		return err
	}
	return nil
}

// push sets the gateway's table from the state and the secrets. The caller holds g.mu.
func (g *Gateway) push(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := g.c.Control.SetTable(ctx, g.table())
	g.set = err == nil
	return err
}

// table is the gateway's table: every workspace, sorted by its microVM's name, and each secret a
// workspace binds, with its value when the host holds one. The caller holds g.mu.
func (g *Gateway) table() egressapi.Table {
	g.forbidden = g.forbiddenNow()
	t := egressapi.Table{Listen: g.c.Listen, Forbidden: g.forbidden, Workspaces: []egressapi.Workspace{}}
	bound := map[egressapi.SecretRef]bool{}
	for _, name := range slices.Sorted(maps.Keys(g.st.Workspaces)) {
		w := g.st.Workspaces[name]
		t.Workspaces = append(t.Workspaces, egressapi.Workspace{ID: w.ID, Source: w.Source, Hosts: w.Hosts, Bindings: w.Bindings})
		for _, b := range w.Bindings {
			bound[b.Secret] = true
		}
	}
	refs := slices.SortedFunc(maps.Keys(bound), func(a, b egressapi.SecretRef) int { return strings.Compare(a.String(), b.String()) })
	for _, ref := range refs {
		if s, ok := g.secrets[ref]; ok {
			t.Secrets = append(t.Secrets, s)
			continue
		}
		t.Secrets = append(t.Secrets, egressapi.Secret{SecretRef: ref, Hosts: g.st.SecretHosts[ref.String()]})
	}
	return t
}

// forbiddenNow is what Forbidden answers, none when it is nil.
func (g *Gateway) forbiddenNow() []netip.Prefix {
	if g.c.Forbidden == nil {
		return nil
	}
	return g.c.Forbidden()
}

// save writes the state, keeping the hosts only of the secrets a workspace binds or the host holds.
// The caller holds g.mu.
func (g *Gateway) save() error {
	keep := map[string]bool{}
	for ref := range g.secrets {
		keep[ref.String()] = true
	}
	for _, w := range g.st.Workspaces {
		for _, b := range w.Bindings {
			keep[b.Secret.String()] = true
		}
	}
	maps.DeleteFunc(g.st.SecretHosts, func(k string, _ []string) bool { return !keep[k] })
	b, err := json.Marshal(g.st)
	if err != nil {
		return err
	}
	return atomicfile.Write(g.c.File, b, 0o600)
}

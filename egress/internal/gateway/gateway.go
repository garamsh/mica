// Package gateway is the egress gateway: an HTTP forward proxy that knows a workspace by the
// source address of its connection, or by the workspace's own unix socket it came in on (ADR 0124
// item 5), carries a CONNECT tunnel only to a destination host the
// workspace may reach and only to an address it checked, and records each tunnel and refusal
// (ADR 0081 items 3, 4, 8, 9 and 14; ADR 0083 items 1 and 2).
package gateway

import (
	"context"
	"crypto/ecdh"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/garamsh/mvmd/egress/internal/ca"
	"github.com/garamsh/mvmd/egress/internal/provider"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// Config is what a Gateway is made from. A nil function is the default named beside it.
type Config struct {
	// Log takes one line for each tunnel and each refusal.
	Log *slog.Logger
	// Listen opens the listener at the table's address: DefaultListen.
	Listen func(addr netip.Addr) (net.Listener, error)
	// Resolve returns the addresses of a destination name: DefaultResolve, the host's resolvers.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial connects to the address the gateway checked: DefaultDial.
	Dial func(ctx context.Context, to netip.AddrPort) (net.Conn, error)
	// HostAddrs returns the host's own addresses, which no destination may resolve to:
	// DefaultHostAddrs.
	HostAddrs func() ([]netip.Addr, error)
	// Authorities keeps each workspace's CA: a Store in DefaultStateDir when nil.
	Authorities *ca.Store
	// Roots verifies a destination's certificate where the gateway opens TLS: the host's trust
	// store when nil.
	Roots *x509.CertPool
	// Keys returns the private keys a secret's value is sealed to, by ID, and an error for each
	// key file it refused (ADR 0104 item 3). It is called at each table and each GET of the keys,
	// so a key placed for a rotation needs no restart. Nil holds no key: every secret is lacked.
	Keys func() (map[string]*ecdh.PrivateKey, []error)
	// ListenLLM opens the LLM listener at the table's address: DefaultListenLLM.
	ListenLLM func(addr netip.Addr) (net.Listener, error)
	// Now is the time an LLM secret's limits and usage are counted at: time.Now.
	Now func() time.Time
	// UsageTick is when the gateway logs the LLM usage of each minute that ended: every minute
	// when nil.
	UsageTick <-chan time.Time
	// ListenSocket opens a workspace's socket, the proxy's or the LLM listener's: ListenUnix.
	ListenSocket func(path string) (net.Listener, error)
	// ControlSocket is the path of the control API's socket, which no workspace's socket may be.
	ControlSocket string
}

// DefaultStateDir is the gateway's state directory, which systemd makes for mvm-egress.service,
// mode 0700: it holds the workspaces' CAs.
const DefaultStateDir = "/var/lib/mvm-egress"

// DefaultKeyDir is the directory of the gateway's private keys (ADR 0104 item 3): in its state
// directory, which only the gateway's user reads.
const DefaultKeyDir = DefaultStateDir + "/keys"

// ErrInvalid is a table that did not check; the gateway keeps the table it had.
var ErrInvalid = errors.New("the table does not check")

// Gateway carries workspaces' CONNECT tunnels by the table it was last given, and opens TLS inside
// those to a destination its workspace's CA was made for.
type Gateway struct {
	conf   Config
	ctx    context.Context
	cancel context.CancelFunc
	conns  sync.WaitGroup

	state atomic.Pointer[state]
	// tokens holds the short-lived tokens obtained for the secrets whose provider issues them.
	tokens *provider.Tokens

	// llm serves the LLM listener; llmClient sends its requests on, and meter counts them.
	llm       *http.Server
	llmClient *http.Client
	meter     *meter
	// records are what the host reads: counts of use, seals that did not open, LLM counts.
	records *records

	mu          sync.Mutex // held while a table is set; guards listener, llmListener and sockets
	listener    net.Listener
	llmListener net.Listener
	// sockets are the listeners of the workspaces' sockets, by path.
	sockets map[string]openSocket
}

// openSocket is the listener of a workspace's socket and the tag it was opened with.
type openSocket struct {
	tag socketTag
	l   net.Listener
}

// state is a table that checked and the CA of each of its workspaces that has one.
type state struct {
	egressapi.Rules
	authorities map[string]*ca.CA
}

// New returns a Gateway that holds no table: it listens nowhere and so carries nothing until
// SetTable gives it one (ADR 0081 item 9).
func New(conf Config) *Gateway {
	if conf.Log == nil {
		conf.Log = slog.Default()
	}
	if conf.Listen == nil {
		conf.Listen = DefaultListen
	}
	if conf.Resolve == nil {
		conf.Resolve = DefaultResolve
	}
	if conf.Dial == nil {
		conf.Dial = DefaultDial
	}
	if conf.HostAddrs == nil {
		conf.HostAddrs = DefaultHostAddrs
	}
	if conf.Authorities == nil {
		conf.Authorities = ca.NewStore(DefaultStateDir)
	}
	if conf.ListenLLM == nil {
		conf.ListenLLM = DefaultListenLLM
	}
	if conf.Now == nil {
		conf.Now = time.Now
	}
	if conf.ListenSocket == nil {
		conf.ListenSocket = ListenUnix
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &Gateway{conf: conf, ctx: ctx, cancel: cancel, meter: newMeter(), records: newRecords(), sockets: map[string]openSocket{}}
	// An answer that redirects is the provider's answer, not a place to send a key or a token to.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := func() *http.Transport {
		return &http.Transport{
			DialContext:     g.dialChecked,
			TLSClientConfig: &tls.Config{RootCAs: conf.Roots, MinVersion: tls.VersionTLS12},
		}
	}
	g.tokens = provider.NewTokens(&http.Client{Timeout: requestTimeout, CheckRedirect: noRedirect, Transport: transport()})
	// A model API's answer may stream for minutes: only its headers are bounded.
	llmTransport := transport()
	llmTransport.ResponseHeaderTimeout = 5 * time.Minute
	g.llmClient = &http.Client{CheckRedirect: noRedirect, Transport: llmTransport}
	g.llm = &http.Server{Handler: http.HandlerFunc(g.serveLLM), ReadHeaderTimeout: requestTimeout,
		BaseContext: func(net.Listener) context.Context { return ctx }, ConnContext: socketContext}
	tick := conf.UsageTick
	if tick == nil {
		t := time.NewTicker(time.Minute)
		tick = t.C
		context.AfterFunc(ctx, t.Stop)
	}
	g.conns.Go(func() { g.logUsage(tick) })
	return g
}

// dialChecked connects to addr, a host and port, as the gateway connects for a workspace: resolved
// once and admitted by the address check against the table's forbidden prefixes. It is how the
// gateway reaches a token provider, whose API URL a secret names, so a secret cannot lead the
// gateway to the host or a Machine either. A refusal is a *provider.DialError with its reason.
func (g *Gateway) dialChecked(_ context.Context, _, addr string) (net.Conn, error) {
	host, port, ok := splitAuthority(addr)
	if !ok {
		return nil, &provider.DialError{Reason: "the provider's address is not a host and a port"}
	}
	st := g.state.Load()
	if st == nil {
		return nil, &provider.DialError{Reason: "the gateway holds no table"}
	}
	up, r := g.connect(host, port, &st.Rules)
	if up == nil {
		return nil, &provider.DialError{Reason: r.reason}
	}
	return up, nil
}

// SetTable replaces the gateway's whole table. A table that does not check is refused with
// ErrInvalid, and one whose listen address or sockets cannot be opened, or whose CAs cannot be read
// or made, with that error; either way the gateway keeps the table and the listeners it had. A
// table with a new listen address opens the new listener before it closes the old one, and one
// with no listen address closes it. A tunnel already carried goes on under the table it was
// checked against.
//
// Each workspace known by its sockets has its two sockets opened, mode 0600 (ADR 0124 item 5): a
// table opens the sockets it adds before it is taken, keeps open the ones the table before held
// for the same workspace, and closes the ones it drops once it is taken. A socket the table before
// gave to another workspace, or to the same workspace's other listener, is refused with
// ErrInvalid, so that a connection already accepted on it never becomes another's; so is a socket
// at the control API's path.
//
// A workspace keeps the CA it has for as long as tables hold it, and a table that no longer holds
// it removes its CA. A workspace that has none gets one when a table first gives it a destination
// that a secret it binds may be put in for, and the CA permits the destinations of that table
// alone (#920, the decision on its plan's item 3). The first table after the gateway starts takes
// the CAs the store kept.
//
// Each secret a workspace binds is opened with the key its KeyID names and its own fields (ADR
// 0104), and the opened values are held in memory alone, in the rules: a table that no longer
// binds a secret drops its value with the rules it replaces. A secret the gateway cannot open is
// one it lacks, and each is logged once a table by name and reason, never by value.
func (g *Gateway) SetTable(t egressapi.Table) error {
	rules, err := t.Check()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	rules = rules.Open(open(g.keys()))
	lacked := map[egressapi.SecretRef]bool{}
	lacking := map[sealKey]string{}
	for a := range rules.All() {
		for _, b := range slices.Concat(a.Bindings, a.LLM) {
			if b.Lacks == "" {
				continue
			}
			lacking[sealKey{use{a.ID, b.Secret}}] = b.Lacks
			if !lacked[b.Secret] {
				lacked[b.Secret] = true
				g.conf.Log.Warn("egress lacks a secret's value", "secret", b.Secret.String(), "reason", b.Lacks)
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return errors.New("the gateway is closed")
	}
	old := g.state.Load()
	var had map[string]*ca.CA
	if old == nil {
		if had, err = g.conf.Authorities.LoadAll(); err != nil {
			return fmt.Errorf("read the workspaces' CAs: %w", err)
		}
	} else {
		had = old.authorities
	}
	want, err := g.wantSockets(rules)
	if err != nil {
		return err
	}
	authorities, err := g.authorities(rules, had)
	if err != nil {
		return err
	}
	opened, err := g.openSockets(want)
	if err != nil {
		return err
	}
	var oldListen netip.Addr
	if old != nil {
		oldListen = old.Listen()
	}
	moved := rules.Listen() != oldListen
	var l, ll net.Listener
	if moved && rules.Listen().IsValid() {
		if l, ll, err = g.listenTCP(rules.Listen()); err != nil {
			closeSockets(opened)
			return err
		}
	}
	g.state.Store(&state{Rules: rules, authorities: authorities})
	for path, s := range g.sockets {
		if _, kept := want[path]; !kept {
			_ = s.l.Close()
			delete(g.sockets, path)
		}
	}
	for path, s := range opened {
		g.sockets[path] = s
		if s.tag.llm {
			g.serveLLMListener(s.l, path)
		} else {
			g.conns.Go(func() { g.accept(s.l, &s.tag) })
		}
	}
	if moved {
		if g.listener != nil {
			_ = g.listener.Close()
			_ = g.llmListener.Close()
		}
		g.listener, g.llmListener = l, ll
		if l != nil {
			g.conns.Go(func() { g.accept(l, nil) })
			g.serveLLMListener(ll, ll.Addr().String())
		}
	}
	g.records.seals(g.conf.Now(), lacking)
	g.tokens.Forget(func(ref egressapi.SecretRef) bool {
		for a := range rules.All() {
			for _, b := range a.Bindings {
				if b.Secret == ref {
					return true
				}
			}
		}
		return false
	})
	for id := range had {
		if authorities[id] != nil {
			continue
		}
		// The table is taken already; a file left behind is removed by the next start's first table.
		if err := g.conf.Authorities.Remove(id); err != nil {
			g.conf.Log.Error("egress remove a workspace's CA", "workspace", id, "err", err)
		}
	}
	return nil
}

// listenTCP opens the proxy's and the LLM listener's TCP listeners at addr, or neither.
func (g *Gateway) listenTCP(addr netip.Addr) (net.Listener, net.Listener, error) {
	l, err := g.conf.Listen(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen at %v: %w", addr, err)
	}
	ll, err := g.conf.ListenLLM(addr)
	if err != nil {
		_ = l.Close()
		return nil, nil, fmt.Errorf("listen for the LLM listener at %v: %w", addr, err)
	}
	return l, ll, nil
}

// serveLLMListener serves the LLM listener on l, which is at where, until l is closed.
func (g *Gateway) serveLLMListener(l net.Listener, where string) {
	g.conns.Go(func() {
		// A listener closed by a move, by a table that drops it or by Close ends Serve; anything
		// else leaves the LLM listener closed, so it is logged.
		if err := g.llm.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			g.conf.Log.Error("egress llm listener stopped", "listen", where, "err", err)
		}
	})
}

// wantSockets returns the tag of each socket of rules's workspaces, by path, or refuses with
// ErrInvalid a socket at the control API's path or one the gateway holds open with another tag.
// It is called with g.mu held.
func (g *Gateway) wantSockets(rules egressapi.Rules) (map[string]socketTag, error) {
	want := map[string]socketTag{}
	for a := range rules.All() {
		if a.Socket == "" {
			continue
		}
		for _, t := range []socketTag{socketOf(a, false), socketOf(a, true)} {
			if g.conf.ControlSocket != "" && t.path == filepath.Clean(g.conf.ControlSocket) {
				return nil, fmt.Errorf("%w: workspace %s: the socket %s is the control API's", ErrInvalid, a.ID, t.path)
			}
			if s, ok := g.sockets[t.path]; ok && s.tag != t {
				return nil, fmt.Errorf("%w: workspace %s: the socket %s is workspace %s's in the table before, and a connection on it may still be open",
					ErrInvalid, a.ID, t.path, s.tag.workspace)
			}
			want[t.path] = t
		}
	}
	return want, nil
}

// openSockets opens each socket of want the gateway does not hold open, in the order of their
// paths, or none: on a failure it closes those it opened. It is called with g.mu held.
func (g *Gateway) openSockets(want map[string]socketTag) (map[string]openSocket, error) {
	opened := map[string]openSocket{}
	for _, path := range slices.Sorted(maps.Keys(want)) {
		t := want[path]
		if _, ok := g.sockets[path]; ok {
			continue
		}
		l, err := g.conf.ListenSocket(path)
		if err != nil {
			closeSockets(opened)
			return nil, fmt.Errorf("listen on the socket %s of workspace %s: %w", path, t.workspace, err)
		}
		if t.llm {
			l = socketListener{Listener: l, tag: t}
		}
		opened[path] = openSocket{tag: t, l: l}
	}
	return opened, nil
}

// closeSockets closes each listener of s, which removes its socket.
func closeSockets(s map[string]openSocket) {
	for _, o := range s {
		_ = o.l.Close()
	}
}

// keys returns the private keys Config.Keys reads, logging each file it refused.
func (g *Gateway) keys() map[string]*ecdh.PrivateKey {
	if g.conf.Keys == nil {
		return nil
	}
	keys, errs := g.conf.Keys()
	for _, err := range errs {
		g.conf.Log.Error("egress refused a key", "err", err)
	}
	return keys
}

// Keys returns the public key of each private key the gateway reads, ordered by ID.
func (g *Gateway) Keys() []egressapi.Key {
	keys := g.keys()
	out := make([]egressapi.Key, 0, len(keys))
	for _, id := range slices.Sorted(maps.Keys(keys)) {
		out = append(out, egressapi.Key{ID: id, PublicKey: keys[id].PublicKey().Bytes()})
	}
	return out
}

// open returns the Opener of keys: a secret's value, and its client secret, opened with the key
// its KeyID names and the info of its own fields.
func open(keys map[string]*ecdh.PrivateKey) egressapi.Opener {
	return func(s egressapi.Secret) ([]byte, []byte, error) {
		k, ok := keys[s.KeyID]
		if !ok {
			return nil, nil, fmt.Errorf("the gateway holds no key %s, which the value is sealed to", s.KeyID)
		}
		f := s.Fields()
		info, err := f.Info(sealed.ValueLabel)
		if err != nil {
			return nil, nil, fmt.Errorf("the secret's fields have no info to open its value with: %w", err)
		}
		v, err := sealed.Open(k, info, s.Sealed)
		if err != nil {
			return nil, nil, errors.New("the sealed value does not open with the key and the secret's fields: it was sealed for another caller, secret, key or fields")
		}
		if s.OAuth == nil || s.OAuth.SealedClientSecret == "" {
			return v, nil, nil
		}
		info, err = f.Info(sealed.ClientSecretLabel)
		if err != nil {
			clear(v)
			return nil, nil, fmt.Errorf("the secret's fields have no info to open its client secret with: %w", err)
		}
		cs, err := sealed.Open(k, info, s.OAuth.SealedClientSecret)
		if err != nil {
			clear(v)
			return nil, nil, errors.New("the sealed client secret does not open with the key and the secret's fields")
		}
		return v, cs, nil
	}
}

// authorities returns the CA of each workspace of rules: the one had holds for it, else a new one
// for its intercepted destinations, saved before it is used; a workspace with neither has none.
func (g *Gateway) authorities(rules egressapi.Rules, had map[string]*ca.CA) (map[string]*ca.CA, error) {
	out := make(map[string]*ca.CA)
	for a := range rules.All() {
		if c, ok := had[a.ID]; ok {
			out[a.ID] = c
			continue
		}
		if len(a.Intercepted) == 0 {
			continue
		}
		c, err := ca.New(a.ID, a.Intercepted, time.Now())
		if err != nil {
			return nil, fmt.Errorf("make the CA of workspace %s: %w", a.ID, err)
		}
		if err := g.conf.Authorities.Save(a.ID, c); err != nil {
			return nil, fmt.Errorf("save the CA of workspace %s: %w", a.ID, err)
		}
		out[a.ID] = c
	}
	return out, nil
}

// Authority returns the certificate of the workspace id's CA in PEM, and false when the table
// holds no such workspace or the workspace has no CA.
func (g *Gateway) Authority(id string) ([]byte, bool) {
	s := g.state.Load()
	if s == nil || s.authorities[id] == nil {
		return nil, false
	}
	return s.authorities[id].CertificatePEM(), true
}

// Health returns whether the gateway holds a table, where it listens and how many workspaces the
// table holds.
func (g *Gateway) Health() egressapi.Health {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.state.Load()
	if r == nil {
		return egressapi.Health{}
	}
	h := egressapi.Health{Table: true, Workspaces: r.Workspaces()}
	if g.listener == nil {
		return h
	}
	if ap, err := netip.ParseAddrPort(g.listener.Addr().String()); err == nil {
		h.Listen = ap
	}
	return h
}

// Close stops listening, removes the workspaces' sockets, ends every connection the gateway holds
// and waits for them.
func (g *Gateway) Close() error {
	g.mu.Lock()
	g.cancel()
	// Closing the LLM server closes the LLM listeners it serves, the sockets' among them.
	err := g.llm.Close()
	if g.listener != nil {
		err = errors.Join(err, g.listener.Close())
	}
	for path, s := range g.sockets {
		if s.tag.llm {
			// Serve may not have taken it yet, so the LLM server may not have closed it.
			_ = s.l.Close()
		} else {
			err = errors.Join(err, s.l.Close())
		}
		delete(g.sockets, path)
	}
	g.mu.Unlock()
	g.conns.Wait()
	return err
}

// acceptRetry is how long the gateway waits after an accept that failed before it accepts again.
const acceptRetry = 100 * time.Millisecond

// accept serves each connection l accepts until l is closed: l is the socket tag names, or the TCP
// listener when tag is nil.
func (g *Gateway) accept(l net.Listener, tag *socketTag) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Out of descriptors, or a connection reset before it was taken: the next may work.
			g.conf.Log.Error("egress accept", "listen", l.Addr().String(), "err", err)
			time.Sleep(acceptRetry)
			continue
		}
		g.conns.Go(func() { g.serve(c, tag) })
	}
}

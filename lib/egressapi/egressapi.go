// Package egressapi is the control API of the egress gateway, mvm-egress: the table mvm-hostd
// sets on it over the unix socket wire.EgressControlSocket, the rules a table that checks becomes,
// and a client (ADR 0081, ADR 0083). It is the one API of this repository the gateway imports, so
// it imports none of them.
package egressapi

import (
	"fmt"
	"iter"
	"maps"
	"net/netip"
	"path/filepath"
	"strings"
)

// The paths of the control API.
const (
	// TablePath takes a Table by PUT and answers 204 when the gateway took it.
	TablePath = "/v1/table"
	// HealthPath answers the gateway's Health by GET.
	HealthPath = "/v1/health"
	// AuthorityPattern answers, by GET, the Authority of the workspace whose id is in the path, and
	// 404 when the gateway holds none for it. AuthorityPath gives a workspace's path.
	AuthorityPattern = "/v1/workspaces/{id}/ca"
	// KeysPath answers, by GET, the Keys the gateway holds the private keys of, which a secret's
	// value is sealed to (ADR 0104 item 2): single-host mode answers them as its gateway keys.
	KeysPath = "/v1/keys"
)

// AuthorityPath returns the path of the Authority of the workspace id.
func AuthorityPath(id string) string { return "/v1/workspaces/" + id + "/ca" }

// Table is everything the gateway answers from, set whole: the address it listens on, the host's
// machine gateway (hostd's --machine-gateway), the prefixes no destination may resolve into (the
// host's Machine prefixes, the management prefix and the mesh pool), every workspace, and the
// secrets the workspaces bind. A table whose workspaces are all known by their sockets, as a
// gateway run on its own on a PC holds (ADR 0124 item 5), needs no listen address, and the gateway
// then listens on no TCP address.
type Table struct {
	Listen     netip.Addr     `json:"listen,omitzero"`
	Forbidden  []netip.Prefix `json:"forbidden"`
	Workspaces []Workspace    `json:"workspaces"`
	Secrets    []Secret       `json:"secrets,omitempty"`
}

// Workspace is one workspace the gateway carries connections for: its id (a Machine's id in
// mvmd), how the gateway knows its connections, the destination hosts it may reach, each as
// ParseDestination takes it, and the placeholders it binds to secrets. A workspace's connections
// come either from its source address, as a Machine's do on a host, or into its own two unix
// sockets, Socket for the proxy and LLMSocket for the LLM listener, as a desktop bot's do on a PC,
// where every bot's address is loopback (ADR 0124 item 5): a workspace names the one or the
// other, never both.
type Workspace struct {
	ID        string     `json:"id"`
	Source    netip.Addr `json:"source,omitzero"`
	Socket    string     `json:"socket,omitempty"`
	LLMSocket string     `json:"llmSocket,omitempty"`
	Hosts     []string   `json:"hosts"`
	Bindings  []Binding  `json:"bindings,omitempty"`
}

// MaxSocketPath is the longest path, in bytes, of a workspace's socket: a unix socket's sun_path
// on macOS holds 104 bytes with the terminating NUL, Linux's 108.
const MaxSocketPath = 103

// Health is what the gateway answers at HealthPath: whether it holds a table, the address it
// listens on when it does, and how many workspaces the table holds.
type Health struct {
	Table      bool           `json:"table"`
	Listen     netip.AddrPort `json:"listen,omitzero"`
	Workspaces int            `json:"workspaces"`
}

// Authority is what the gateway answers at AuthorityPath: the certificate of the workspace's CA,
// in PEM, which a client in the workspace trusts for the hosts the gateway opens TLS for.
type Authority struct {
	Certificate string `json:"certificate"`
}

// Keys is what the gateway answers at KeysPath: the public key of each private key it read from
// its key directory, ordered by ID.
type Keys struct {
	Keys []Key `json:"keys"`
}

// Key is a gateway key: its ID, the SHA-256 of PublicKey in lowercase hexadecimal, and the
// X25519 public key's 32 bytes, base64 in JSON.
type Key struct {
	ID        string `json:"id"`
	PublicKey []byte `json:"publicKey"`
}

// ErrorAnswer is the body of a refusal or failure the control API answers.
type ErrorAnswer struct {
	Message string `json:"message"`
}

// Rules is a table that checked, in the form the gateway answers connections from.
type Rules struct {
	listen    netip.Addr
	forbidden []netip.Prefix
	bySource  map[netip.Addr]Allowed
	// bySocket holds the workspaces known by their sockets, by the path of their proxy socket, and
	// llmSockets the path of each one's proxy socket by the path of its LLM socket.
	bySocket   map[string]Allowed
	llmSockets map[string]string
	// secrets are the table's secrets by name, as it gave them, sealed, for Open.
	secrets map[SecretRef]Secret
}

// Allowed is what one workspace may reach: its id, its destinations, the destinations among them
// that a secret it binds may be put in for, which a CA made for it permits (ADR 0081 item 13), the
// placeholders it binds, and apart from those the placeholders it binds to an LLM secret, which
// only the LLM listener puts in and whose hosts are not intercepted (ADR 0111).
//
// Socket and LLMSocket are the paths of the workspace's sockets, empty for a workspace known by its
// source address.
type Allowed struct {
	ID           string
	Socket       string
	LLMSocket    string
	Destinations []Destination
	Intercepted  []Destination
	Bindings     []Bound
	LLM          []Bound
}

// LLMBinding returns the binding of a's to the LLM secret of its caller named name, and false when
// a binds none.
func (a Allowed) LLMBinding(name string) (Bound, bool) {
	for _, b := range a.LLM {
		if b.Secret.Name == name {
			return b, true
		}
	}
	return Bound{}, false
}

// Check returns the rules of t, or refuses t whole: a listen address that is not IPv4 or is
// unspecified, multicast or the broadcast address, or none while a workspace names a source; a
// prefix that is not in its masked form; a workspace whose id is not a DNS label, that names
// neither a source address nor both its sockets, or a source and a socket, whose source address is
// not IPv4 or IPv6 in its own form or is unspecified or multicast, whose socket checkSocket
// refuses, or whose hosts are more than MaxHosts or one of them not a destination; two workspaces
// of one id or one source address, and two sockets of one path; and a secret or a binding
// checkSecrets or checkBindings refuses.
func (t Table) Check() (Rules, error) {
	if t.Listen.IsValid() {
		switch {
		case !t.Listen.Is4():
			return Rules{}, fmt.Errorf("the listen address %v is not IPv4", t.Listen)
		case t.Listen.IsUnspecified(), t.Listen.IsMulticast(), t.Listen == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
			return Rules{}, fmt.Errorf("the listen address %v is not one address of the host", t.Listen)
		}
	}
	for i, p := range t.Forbidden {
		if !p.IsValid() || p != p.Masked() {
			return Rules{}, fmt.Errorf("forbidden[%d] %v is not a prefix in its masked form", i, p)
		}
	}
	secrets, err := checkSecrets(t.Secrets)
	if err != nil {
		return Rules{}, err
	}
	r := Rules{listen: t.Listen, forbidden: t.Forbidden, bySource: make(map[netip.Addr]Allowed, len(t.Workspaces)),
		bySocket: map[string]Allowed{}, llmSockets: map[string]string{}, secrets: make(map[SecretRef]Secret, len(t.Secrets))}
	for _, s := range t.Secrets {
		r.secrets[s.SecretRef] = s
	}
	ids := make(map[string]bool, len(t.Workspaces))
	paths := map[string]bool{}
	for i, w := range t.Workspaces {
		switch {
		case !label.MatchString(w.ID):
			return Rules{}, fmt.Errorf("workspaces[%d]: the id %q is not a DNS label", i, w.ID)
		case ids[w.ID]:
			return Rules{}, fmt.Errorf("workspaces[%d]: the id %q is another workspace's", i, w.ID)
		case len(w.Hosts) > MaxHosts:
			return Rules{}, fmt.Errorf("workspaces[%d]: names more than %d hosts", i, MaxHosts)
		}
		if err := w.checkKnownBy(paths); err != nil {
			return Rules{}, fmt.Errorf("workspaces[%d]: %w", i, err)
		}
		if w.Source.IsValid() {
			if !t.Listen.IsValid() {
				return Rules{}, fmt.Errorf("workspaces[%d] names a source and the table no listen address", i)
			}
			if _, taken := r.bySource[w.Source]; taken {
				return Rules{}, fmt.Errorf("workspaces[%d]: the source %v is another workspace's", i, w.Source)
			}
		}
		a := Allowed{ID: w.ID, Socket: w.Socket, LLMSocket: w.LLMSocket, Destinations: make([]Destination, 0, len(w.Hosts))}
		for j, h := range w.Hosts {
			d, err := ParseDestination(h)
			if err != nil {
				return Rules{}, fmt.Errorf("workspaces[%d].hosts[%d]: %w", i, j, err)
			}
			a.Destinations = append(a.Destinations, d)
		}
		bound, err := checkBindings(w.Bindings, secrets)
		if err != nil {
			return Rules{}, fmt.Errorf("workspaces[%d]: %w", i, err)
		}
		var hosts []Destination
		for _, b := range bound {
			if b.LLM != nil {
				a.LLM = append(a.LLM, b)
				continue
			}
			a.Bindings = append(a.Bindings, b)
			hosts = append(hosts, b.Hosts...)
		}
		a.Intercepted = intersect(a.Destinations, hosts)
		ids[w.ID] = true
		r.put(a, w.Source)
	}
	return r, nil
}

// checkKnownBy refuses a workspace that names neither a source nor both its sockets, or a source
// and a socket, whose source is not one address, or whose socket checkSocket refuses or is a path
// in paths, which holds the paths of the workspaces before it and takes w's.
func (w Workspace) checkKnownBy(paths map[string]bool) error {
	switch {
	case w.Source.IsValid() && (w.Socket != "" || w.LLMSocket != ""):
		return fmt.Errorf("names both the source %v and a socket", w.Source)
	case w.Source.IsValid():
		if w.Source.Is4In6() || w.Source.Zone() != "" || w.Source.IsUnspecified() || w.Source.IsMulticast() {
			return fmt.Errorf("the source %v is not one address", w.Source)
		}
		return nil
	case w.Socket == "" && w.LLMSocket == "":
		return fmt.Errorf("the source %v is not one address, and the workspace names no socket", w.Source)
	case w.Socket == "" || w.LLMSocket == "":
		return fmt.Errorf("names one of its two sockets, socket %q and llmSocket %q", w.Socket, w.LLMSocket)
	}
	for _, p := range []string{w.Socket, w.LLMSocket} {
		if err := checkSocket(p); err != nil {
			return err
		}
		if paths[p] {
			return fmt.Errorf("the socket %s is another socket's", p)
		}
		paths[p] = true
	}
	return nil
}

// checkSocket refuses a socket path that is not absolute and clean, as filepath.Clean leaves it,
// that holds a NUL, or that is longer than MaxSocketPath.
func checkSocket(p string) error {
	switch {
	case !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, 0):
		return fmt.Errorf("the socket %q is not an absolute path in its clean form", p)
	case len(p) > MaxSocketPath:
		return fmt.Errorf("the socket %s is longer than %d bytes", p, MaxSocketPath)
	}
	return nil
}

// put holds a in r: by src when a is known by its source address, else by its sockets.
func (r Rules) put(a Allowed, src netip.Addr) {
	if a.Socket == "" {
		r.bySource[src] = a
		return
	}
	r.bySocket[a.Socket] = a
	r.llmSockets[a.LLMSocket] = a.Socket
}

// Opener opens the sealed value of s and, for an oauthRefresh secret whose client authenticates by
// secret, its sealed client secret, or says, without either, why it cannot: no key of s's KeyID,
// or a seal that does not open with it and s's fields.
type Opener func(s Secret) (value, clientSecret []byte, err error)

// Open returns r with the value of each secret its workspaces bind opened by open, once each,
// and checked by CheckValue, and an oauthRefresh secret's client secret by CheckClientSecret. A
// secret open cannot open, or whose value or client secret does not check, is one the gateway
// lacks, and its Bound's Lacks says why, naming neither (ADR 0104 item 6). r is not changed.
func (r Rules) Open(open Opener) Rules {
	out := r
	out.bySource = make(map[netip.Addr]Allowed, len(r.bySource))
	out.bySocket = make(map[string]Allowed, len(r.bySocket))
	opened := map[SecretRef]Bound{}
	each := func(in []Bound) []Bound {
		if in == nil {
			return nil
		}
		bs := make([]Bound, len(in))
		for i, b := range in {
			o, ok := opened[b.Secret]
			if !ok {
				o = r.open(b, open)
				opened[b.Secret] = o
			}
			o.Placeholder = b.Placeholder
			bs[i] = o
		}
		return bs
	}
	for src, a := range r.bySource {
		a.Bindings, a.LLM = each(a.Bindings), each(a.LLM)
		out.bySource[src] = a
	}
	for path, a := range r.bySocket {
		a.Bindings, a.LLM = each(a.Bindings), each(a.LLM)
		out.bySocket[path] = a
	}
	return out
}

// open returns b with its value, and its client secret, opened, or with Lacks set.
func (r Rules) open(b Bound, open Opener) Bound {
	if b.Lacks != "" {
		return b
	}
	s := r.secrets[b.Secret]
	v, cs, err := open(s)
	defer clear(v)
	defer clear(cs)
	if err != nil {
		b.Lacks = err.Error()
		return b
	}
	if err := CheckValue(s.Provider, v); err != nil {
		b.Lacks = err.Error()
		return b
	}
	if b.OAuth != nil && b.OAuth.ClientAuth != ClientAuthNone {
		if err := CheckClientSecret(cs); err != nil {
			b.Lacks = err.Error()
			return b
		}
		o := *b.OAuth
		o.ClientSecret = Value(cs)
		b.OAuth = &o
	}
	b.Value = Value(v)
	return b
}

// Listen returns the address the gateway listens on, and the zero Addr when it listens on no TCP
// address.
func (r Rules) Listen() netip.Addr { return r.listen }

// Forbidden returns the prefixes no destination may resolve into.
func (r Rules) Forbidden() []netip.Prefix { return r.forbidden }

// Workspaces returns how many workspaces the rules hold, by source address and by socket.
func (r Rules) Workspaces() int { return len(r.bySource) + len(r.bySocket) }

// All returns every workspace of the rules, those known by their source address and those by
// their sockets, in no set order.
func (r Rules) All() iter.Seq[Allowed] {
	return func(yield func(Allowed) bool) {
		for a := range maps.Values(r.bySource) {
			if !yield(a) {
				return
			}
		}
		for a := range maps.Values(r.bySocket) {
			if !yield(a) {
				return
			}
		}
	}
}

// LookupSocket returns the workspace one of whose sockets is at path, and false when none is.
func (r Rules) LookupSocket(path string) (Allowed, bool) {
	if proxy, ok := r.llmSockets[path]; ok {
		path = proxy
	}
	a, ok := r.bySocket[path]
	return a, ok
}

// Lookup returns the workspace whose source address is src, and false when none is.
func (r Rules) Lookup(src netip.Addr) (Allowed, bool) {
	a, ok := r.bySource[src]
	return a, ok
}

// Intercepts reports whether one of a's intercepted destinations matches host and port.
func (a Allowed) Intercepts(host string, port uint16) bool {
	for _, d := range a.Intercepted {
		if d.Matches(host, port) {
			return true
		}
	}
	return false
}

// Permits reports whether one of a's destinations matches host and port.
func (a Allowed) Permits(host string, port uint16) bool {
	for _, d := range a.Destinations {
		if d.Matches(host, port) {
			return true
		}
	}
	return false
}

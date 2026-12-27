// Package hostnet is the machine.Network adapter for a Linux node: one routed,
// dual-stack tap per Machine and one nftables table micad owns, as ADRs 0011,
// 0012 and 0015 decide. It talks to the kernel through netlink only
// (github.com/vishvananda/netlink for links, addresses and routes,
// github.com/google/nftables for the rules) and runs no external command.
//
// Nothing in the adapter is durable. A Machine's identity and policy are the
// inside's, held in its records, and Reconcile takes them back after a restart
// before any call is served. What persists in the kernel is the tap and the
// table, so a running Machine stays filtered while micad is down.
package hostnet

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Config is what the node's configuration says about its network (ADR 0011).
type Config struct {
	// Name is the daemon's network name on the node, three lowercase letters:
	// its taps start with it and "d", its free slots with it and "s", and its
	// nftables tables are named as its taps start. Each daemon of a node needs a
	// name of its own, or each one's restart removes the other's taps and
	// rules. Empty is DefaultName.
	Name string
	// IPv4Prefix and IPv6Prefix are the node's prefixes. An invalid one means
	// the node does not serve that family, and its taps drop it entirely.
	IPv4Prefix, IPv6Prefix netip.Prefix
	// IPv4Gateway is the host side of every tap, inside IPv4Prefix. It is
	// required when the node serves IPv4. The IPv6 gateway is always fe80::1.
	IPv4Gateway netip.Addr
	// Resolvers are the resolvers the guest is told.
	Resolvers []netip.Addr
	// VMMUIDRange is the node's range of VMM users, whose own sockets may send
	// no IP traffic (ADR 0015).
	VMMUIDRange machine.UIDRange
	// ClientMark is the socket mark that admits the client's own TCP
	// connections from the node to its Machines ahead of their ingress
	// policy (ADR 0200). Zero admits none.
	ClientMark uint32
	// NoMasquerade are destination prefixes, each in a family the node serves,
	// that a Machine's traffic reaches with its own source address (ADR 0049).
	NoMasquerade []netip.Prefix
	// AllowPrefixes are prefixes inside the private, shared or link-local
	// ranges that a Machine's new connections may still reach (ADR 0114).
	// Empty by default.
	AllowPrefixes []netip.Prefix
	// PoolSize is how many network slots the adapter keeps prepared for
	// Machines that ask for no address (ADR 0118 item 2). Zero keeps none.
	PoolSize int
	// Gateway is the egress gateway every Machine of the node leaves
	// through (ADR 0118 item 7). Its zero value sends none there.
	Gateway Gateway
}

// Gateway is where the node sends what its Machines send out: TCP 80 and
// 443 and port 53 to the gateway's listeners, at an IPv4 address of the node.
// With TCPPort set the rest of a Machine's TCP goes to that listener too, but
// port 25, which is dropped; without it the rest of its TCP follows its policy.
// Every other protocol of IPv4 and all IPv6 are dropped.
type Gateway struct {
	// Address is the IPv4 address of the node the gateway listens on.
	Address netip.Addr
	// HTTPPort, TLSPort and DNSPort are the gateway's listeners a Machine's
	// TCP 80, TCP 443 and UDP and TCP 53 are sent to.
	HTTPPort, TLSPort, DNSPort uint16
	// Ports are the gateway's other TCP ports a Machine reaches at Address
	// itself: its proxy and its LLM listener.
	Ports []uint16
	// TCPPort is the gateway's listener a Machine's TCP to any other port is
	// sent to, which reads where the connection was going; zero sends none.
	TCPPort uint16
}

// On reports whether the node sends its Machines to a gateway.
func (g Gateway) On() bool { return g.Address.IsValid() }

// tcpPorts are the gateway's TCP ports a Machine reaches.
func (g Gateway) tcpPorts() []uint16 {
	ports := append([]uint16{g.HTTPPort, g.TLSPort, g.DNSPort}, g.Ports...)
	if g.TCPPort != 0 {
		ports = append(ports, g.TCPPort)
	}
	return ports
}

func (g Gateway) validate(servesIPv4 bool) error {
	if !g.On() {
		if g.HTTPPort != 0 || g.TLSPort != 0 || g.DNSPort != 0 || g.TCPPort != 0 || len(g.Ports) > 0 {
			return errors.New("the gateway's ports are set and its address is not")
		}
		return nil
	}
	a := g.Address
	switch {
	case !a.Is4():
		return fmt.Errorf("gateway address %s is not an IPv4 address", a)
	case !servesIPv4:
		return fmt.Errorf("gateway address %s is IPv4 and the node does not serve IPv4", a)
	case a.IsLoopback(), a.IsUnspecified(), a.IsMulticast(), a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		return fmt.Errorf("gateway address %s is not one address of the node", a)
	}
	seen := map[uint16]bool{}
	for _, p := range g.tcpPorts() {
		switch {
		case p == 0:
			return errors.New("a gateway port is 0")
		case seen[p]:
			return fmt.Errorf("gateway port %d is named twice", p)
		}
		seen[p] = true
	}
	return nil
}

// Network implements machine.Network on the host it runs on.
type Network struct {
	cfg Config
	// names are the names of the daemon's taps and tables, from cfg.Name.
	names names

	// mu serialises every call: each is a short sequence of kernel changes
	// that must not interleave with another's.
	mu   sync.Mutex
	held map[machine.MachineID]machine.NetworkIdentity
	// free are the slots ready to be taken, the next one first, and taken the
	// slot each Machine took (slots.go).
	free  []slot
	taken map[machine.MachineID]slot
	// filling is whether a background fill runs, closed whether Close was
	// called, and fillers counts the fills Close waits for.
	filling, closed bool
	fillers         sync.WaitGroup
}

var _ machine.Network = (*Network)(nil)

// New checks the configuration and returns an adapter that holds nothing. The
// kernel is not touched until the first call.
func New(cfg Config) (*Network, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	name := cfg.Name
	if name == "" {
		name = DefaultName
	}
	return &Network{cfg: cfg, names: namesOf(name), held: make(map[machine.MachineID]machine.NetworkIdentity), taken: make(map[machine.MachineID]slot)}, nil
}

// Validate refuses a configuration no node can serve.
func (c Config) Validate() error {
	if c.Name != "" && (len(c.Name) != 3 || strings.Trim(c.Name, "abcdefghijklmnopqrstuvwxyz") != "") {
		return fmt.Errorf("network name %q is not three lowercase letters", c.Name)
	}
	v4, v6 := c.IPv4Prefix.IsValid(), c.IPv6Prefix.IsValid()
	switch {
	case !v4 && !v6:
		return errors.New("the node serves neither IPv4 nor IPv6")
	case v4 && !c.IPv4Prefix.Addr().Is4():
		return fmt.Errorf("IPv4 prefix %s is not an IPv4 prefix", c.IPv4Prefix)
	case v6 && (!c.IPv6Prefix.Addr().Is6() || c.IPv6Prefix.Addr().Is4In6()):
		return fmt.Errorf("IPv6 prefix %s is not an IPv6 prefix", c.IPv6Prefix)
	case v4 && !c.IPv4Prefix.Contains(c.IPv4Gateway):
		return fmt.Errorf("IPv4 gateway %s is not inside %s", c.IPv4Gateway, c.IPv4Prefix)
	case v4 && c.IPv4Prefix.Bits() > 29:
		return fmt.Errorf("IPv4 prefix %s is too small to hold a gateway and a Machine", c.IPv4Prefix)
	case v6 && c.IPv6Prefix.Bits() > 120:
		return fmt.Errorf("IPv6 prefix %s is too small to hold Machines", c.IPv6Prefix)
	}
	for _, p := range []netip.Prefix{c.IPv4Prefix, c.IPv6Prefix} {
		if err := usablePrefix(p); err != nil {
			return err
		}
	}
	if v4 {
		p := c.IPv4Prefix.Masked()
		if c.IPv4Gateway == p.Addr() || !p.Contains(c.IPv4Gateway.Next()) {
			return fmt.Errorf("IPv4 gateway %s is the network or broadcast address of %s", c.IPv4Gateway, c.IPv4Prefix)
		}
	}
	for _, r := range c.Resolvers {
		if !r.IsValid() {
			return errors.New("a resolver address is invalid")
		}
	}
	for _, p := range c.NoMasquerade {
		a := p.Addr()
		switch {
		case !p.IsValid():
			return errors.New("a no-masquerade prefix is invalid")
		case a.Is4() && !v4:
			return fmt.Errorf("no-masquerade prefix %s is IPv4 and the node does not serve IPv4", p)
		case a.Is6() && (!v6 || a.Is4In6()):
			return fmt.Errorf("no-masquerade prefix %s is IPv6 and the node does not serve IPv6", p)
		}
	}
	for _, p := range c.AllowPrefixes {
		if !p.IsValid() {
			return errors.New("an allowed prefix is invalid")
		}
	}
	if c.PoolSize < 0 || uint64(c.PoolSize) > uint64(c.MachineAddresses()) {
		return fmt.Errorf("a pool of %d network slots does not fit the %d addresses the prefixes hold", c.PoolSize, c.MachineAddresses())
	}
	if err := c.Gateway.validate(v4); err != nil {
		return err
	}
	return c.VMMUIDRange.Validate()
}

// usablePrefix refuses a prefix Machines cannot be addressed from: all
// addresses (nothing is outside it, so nothing is masqueraded), or loopback,
// link-local or multicast space. An invalid prefix is a family not served.
func usablePrefix(p netip.Prefix) error {
	if !p.IsValid() {
		return nil
	}
	a := p.Masked().Addr()
	switch {
	case p.Bits() == 0:
		return fmt.Errorf("prefix %s holds every address", p)
	case a.IsLoopback(), a.IsLinkLocalUnicast(), a.IsMulticast(), a.IsUnspecified():
		return fmt.Errorf("prefix %s is loopback, link-local, multicast or unspecified space", p)
	}
	return nil
}

// Allocate implements machine.Network. It takes the MAC and the addresses want
// names (ADR 0069) and chooses the rest: one address per family the node serves.
// It returns what it chose before for the same Machine. It holds routed (ADR
// 0061) with them, after refusing a family the node does not serve
// (machine.ErrInvalid) and an overlap with the node's Machine prefix or what
// another Machine holds (machine.ErrConflict).
func (n *Network) Allocate(ctx context.Context, id machine.MachineID, want machine.Want, routed ...netip.Prefix) (machine.NetworkIdentity, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if have, ok := n.held[id]; ok {
		return have, nil
	}
	if err := n.checkRouted(id, routed); err != nil {
		return machine.NetworkIdentity{}, err
	}
	identity, err := n.allocate(id, want)
	if err != nil {
		return machine.NetworkIdentity{}, err
	}
	identity.RoutedPrefixes = slices.Clone(routed)
	n.held[id] = identity
	return identity, nil
}

// Apply implements machine.Network.
func (n *Network) Apply(ctx context.Context, id machine.MachineID, user machine.User, policy machine.NetworkPolicy) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	identity, ok := n.held[id]
	if !ok {
		return "", fmt.Errorf("Machine %q holds no network identity on this node", id)
	}
	m, err := n.machineNet(id, identity, user, policy)
	if err != nil {
		return "", err
	}
	if err := n.apply(ctx, m); err != nil {
		return "", fmt.Errorf("apply the network of Machine %q: %w", id, err)
	}
	return m.tap, nil
}

// Replace implements machine.Network: the Machine's egress and ingress chains
// are flushed and given the policy's rules in one nftables transaction, so a
// packet meets either the old policy or the new one, and a failed commit
// leaves the old (ADR 0163). Its tap, its addresses and the connections the
// old policy opened are left as they are.
func (n *Network) Replace(ctx context.Context, id machine.MachineID, policy machine.NetworkPolicy) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.held[id]; !ok {
		return fmt.Errorf("Machine %q holds no network identity on this node", id)
	}
	if err := n.replacePolicy(ctx, n.names.tapName(id), policy); err != nil {
		return fmt.Errorf("replace the network policy of Machine %q: %w", id, err)
	}
	return nil
}

// Withdraw implements machine.Network. The tap of a Machine that took a slot
// goes back to being the slot's, still held by the Machine.
func (n *Network) Withdraw(ctx context.Context, id machine.MachineID) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.withdrawMachine(id); err != nil {
		return fmt.Errorf("withdraw the network of Machine %q: %w", id, err)
	}
	return nil
}

// Release implements machine.Network. A slot the Machine took goes back to the
// pool, its rules gone, to be taken again.
func (n *Network) Release(ctx context.Context, id machine.MachineID) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.withdrawMachine(id); err != nil {
		return fmt.Errorf("release the network of Machine %q: %w", id, err)
	}
	delete(n.held, id)
	if err := n.giveBack(id); err != nil {
		return fmt.Errorf("return the network slot of Machine %q: %w", id, err)
	}
	return nil
}

// withdrawMachine withdraws the Machine's tap and records the name a slot's
// tap took back. A slot whose tap is gone, deleted because it could not be
// returned to the slot's state, is no longer the Machine's: its addresses are
// then the Machine's alone, freed at its Release. Callers hold n.mu.
func (n *Network) withdrawMachine(id machine.MachineID) error {
	name, err := n.withdraw(n.names.tapName(id))
	s, ok := n.taken[id]
	switch {
	case !ok:
	case name != "":
		s.tap = name
		n.taken[id] = s
	default:
		link, lerr := linkOf(s.tap)
		if lerr != nil {
			return errors.Join(err, lerr)
		}
		if link == nil {
			delete(n.taken, id)
		}
	}
	return err
}

// Close stops filling the pool and waits for a fill in progress to end. The
// slots stay in the kernel for the next start to find; every other call still
// works.
func (n *Network) Close() {
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	n.fillers.Wait()
}

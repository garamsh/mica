package runtimeapifake

import (
	"fmt"
	"net/netip"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// WithMachinePrefix gives the node a network serving IPv4 alone, of the Machine prefix, which
// runtime info reports (RA-93): each Machine is given the address it asks for inside the prefix, or
// the lowest one no Machine holds after the network address, and keeps the routed prefixes it asks
// for (RA-81, RA-82). Without it the node has no network: it reports no prefix, gives no address
// and refuses a request for one.
func WithMachinePrefix(prefix netip.Prefix) Option {
	return func(s *Server) { s.prefix = prefix.Masked() }
}

// maxRoutedPrefixes is the most routed prefixes a Machine owns (RA-82).
const maxRoutedPrefixes = 4

// network answers the address a Machine of the request is given and the routed prefixes it keeps,
// or the refusal of either as RA-81 and RA-82 state it, the rules on IPv6 aside since the node
// serves IPv4 alone. Restore Machine takes no address, so ipv4 is empty for it. s.mu is held.
func (s *Server) network(ipv4, ipv6 string, routed []string) (address string, prefixes []string, err error) {
	if !s.prefix.IsValid() {
		if ipv4 != "" || ipv6 != "" || len(routed) > 0 {
			return "", nil, invalid("the node assigns no addresses: it has no network")
		}
		return "", nil, nil
	}
	if ipv6 != "" {
		return "", nil, invalid("requested address " + ipv6 + " is in a family the node does not serve")
	}
	held := s.heldAddresses()
	var a netip.Addr
	if ipv4 != "" {
		if a, err = s.requested(ipv4, held); err != nil {
			return "", nil, err
		}
	} else {
		for a = s.prefix.Addr().Next(); held[a] && s.prefix.Contains(a.Next()); a = a.Next() {
		}
		if held[a] || !s.prefix.Contains(a.Next()) {
			return "", nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "every address of "+s.prefix.String()+" is held")
		}
	}
	if prefixes, err = s.routed(routed); err != nil {
		return "", nil, err
	}
	return a.String(), prefixes, nil
}

// requested checks an address a request asks for. s.mu is held.
func (s *Server) requested(ipv4 string, held map[netip.Addr]bool) (netip.Addr, error) {
	a, err := netip.ParseAddr(ipv4)
	switch {
	case err != nil || !a.Is4():
		return netip.Addr{}, invalid("requested address " + ipv4 + " is not an IPv4 address")
	case !s.prefix.Contains(a):
		return netip.Addr{}, invalid(fmt.Sprintf("requested address %s is outside the node's Machine prefix %s", a, s.prefix))
	case a == s.prefix.Addr():
		return netip.Addr{}, invalid(fmt.Sprintf("requested address %s is the network address of %s", a, s.prefix))
	case !s.prefix.Contains(a.Next()):
		return netip.Addr{}, invalid(fmt.Sprintf("requested address %s is the broadcast address of %s", a, s.prefix))
	case held[a]:
		return netip.Addr{}, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "requested address "+a.String()+" is held by another Machine")
	}
	return a, nil
}

// routed checks the routed prefixes a request asks for, IPv4 ones from /16 to /32 with their host
// bits clear, overlapping neither each other, the Machine prefix nor another Machine's. s.mu is
// held.
func (s *Server) routed(routed []string) ([]string, error) {
	if len(routed) > maxRoutedPrefixes {
		return nil, invalid(fmt.Sprintf("%d routed prefixes are more than %d", len(routed), maxRoutedPrefixes))
	}
	var asked []netip.Prefix
	for _, r := range routed {
		p, err := netip.ParsePrefix(r)
		switch {
		case err != nil || !p.Addr().Is4() || p.Bits() < 16:
			return nil, invalid("routed prefix " + r + " is not an IPv4 prefix from /16 to /32")
		case p.Masked() != p:
			return nil, invalid("routed prefix " + r + " has host bits set")
		case p.Overlaps(s.prefix):
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "routed prefix "+r+" overlaps the node's Machine prefix "+s.prefix.String())
		}
		for _, q := range asked {
			if p.Overlaps(q) {
				return nil, invalid("routed prefixes " + q.String() + " and " + r + " overlap")
			}
		}
		for _, m := range s.machines {
			for _, other := range m.pb.GetRoutedPrefixes() {
				if q, err := netip.ParsePrefix(other); err == nil && p.Overlaps(q) {
					return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "routed prefix "+r+" overlaps routed prefix "+other+" of Machine "+m.pb.GetId())
				}
			}
		}
		asked = append(asked, p)
	}
	if len(routed) == 0 {
		return nil, nil
	}
	return append([]string(nil), routed...), nil
}

// heldAddresses answers the addresses the node's Machines hold. s.mu is held.
func (s *Server) heldAddresses() map[netip.Addr]bool {
	held := map[netip.Addr]bool{}
	for _, m := range s.machines {
		for _, a := range m.pb.GetAddresses() {
			if addr, err := netip.ParseAddr(a); err == nil {
				held[addr] = true
			}
		}
	}
	return held
}

// machinePrefixes answers the Machine prefixes runtime info reports: the one WithMachinePrefix
// names, or none.
func (s *Server) machinePrefixes() []string {
	if !s.prefix.IsValid() {
		return nil
	}
	return []string{s.prefix.String()}
}

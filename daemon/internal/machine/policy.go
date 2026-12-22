package machine

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
)

// Protocol is the protocol a network rule matches.
type Protocol int

const (
	// ProtocolAny matches any protocol of the prefix's family.
	ProtocolAny Protocol = iota
	ProtocolTCP
	ProtocolUDP
	// ProtocolICMP is IPv4 only.
	ProtocolICMP
	// ProtocolICMPv6 is IPv6 only.
	ProtocolICMPv6
)

// PortRange is an inclusive range of ports.
type PortRange struct {
	First, Last uint16
}

// NetworkRule allows packets to (egress) or from (ingress) a prefix.
type NetworkRule struct {
	Prefix   netip.Prefix
	Protocol Protocol
	// Ports is empty for every port; only TCP and UDP rules may set it.
	Ports []PortRange
}

// NetworkPolicy is an allow-list. Both lists empty blocks all traffic.
type NetworkPolicy struct {
	Egress  []NetworkRule
	Ingress []NetworkRule
}

func (p NetworkPolicy) clone() NetworkPolicy {
	p.Egress = cloneRules(p.Egress)
	p.Ingress = cloneRules(p.Ingress)
	return p
}

func cloneRules(rules []NetworkRule) []NetworkRule {
	rules = slices.Clone(rules)
	for i := range rules {
		rules[i].Ports = slices.Clone(rules[i].Ports)
	}
	return rules
}

// samePolicy is whether two policies hold the same rules in the same order, an
// empty list and none being the same.
func samePolicy(a, b NetworkPolicy) bool {
	sameRule := func(x, y NetworkRule) bool {
		return x.Prefix == y.Prefix && x.Protocol == y.Protocol && slices.Equal(x.Ports, y.Ports)
	}
	return slices.EqualFunc(a.Egress, b.Egress, sameRule) && slices.EqualFunc(a.Ingress, b.Ingress, sameRule)
}

// SetNetworkPolicy implements Service. The tap of a Machine that has one is
// changed first, so the record never names a policy the tap does not enforce
// for longer than the call; a record that cannot be written puts the old
// policy back at the tap, and a tap that cannot take it back leaves the
// Machine Faulted, since its enforcement is then unknown.
func (s *service) SetNetworkPolicy(ctx context.Context, id MachineID, policy NetworkPolicy) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	m := *rec.Machine
	if err := s.requireNotFaulted(m, "set network policy"); err != nil {
		return err
	}
	if err := policy.validate(); err != nil {
		return fail(ErrInvalid, "network policy: %v", err)
	}
	if samePolicy(m.Policy, policy) {
		return nil
	}
	tapped := m.State == StateRunning || m.State == StatePaused
	if tapped {
		if err := s.network.Replace(ctx, id, policy.clone()); err != nil {
			return fail(ErrFailed, "replace the network policy at the tap: %v", err)
		}
	}
	next := m.clone()
	next.Policy = policy.clone()
	if err := s.commit(ctx, rec, next); err != nil {
		if !tapped {
			return fail(ErrFailed, "record the network policy: %v", err)
		}
		cctx, ccancel := s.compensating(ctx)
		defer ccancel()
		if back := s.network.Replace(cctx, id, m.Policy.clone()); back != nil {
			return s.unrecorded(rec, fmt.Errorf("%v; the policy in effect before could not be put back at the tap: %v", err, back))
		}
		return fail(ErrFailed, "record the network policy, the one in effect before put back at the tap: %v", err)
	}
	return nil
}

// validate rejects a policy by the rules of runtime-api.md §Network policy.
func (p NetworkPolicy) validate() error {
	for _, rules := range [][]NetworkRule{p.Egress, p.Ingress} {
		for _, r := range rules {
			if err := r.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r NetworkRule) validate() error {
	if !r.Prefix.IsValid() {
		return fmt.Errorf("network rule has an unparseable prefix")
	}
	v4 := r.Prefix.Addr().Is4()
	switch {
	case r.Protocol == ProtocolICMP && !v4:
		return fmt.Errorf("ICMP rule %s needs an IPv4 prefix", r.Prefix)
	case r.Protocol == ProtocolICMPv6 && v4:
		return fmt.Errorf("ICMPv6 rule %s needs an IPv6 prefix", r.Prefix)
	case len(r.Ports) > 0 && r.Protocol != ProtocolTCP && r.Protocol != ProtocolUDP:
		return fmt.Errorf("rule %s sets ports on a protocol that has none", r.Prefix)
	}
	for _, pr := range r.Ports {
		if pr.First < 1 || pr.First > pr.Last {
			return fmt.Errorf("rule %s has the port range %d-%d", r.Prefix, pr.First, pr.Last)
		}
	}
	return nil
}

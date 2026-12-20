package hostnet

import (
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
)

// privateRanges are the destinations no Machine reaches unless mvmd knows them
// (ADR 0114): private, shared (carrier-grade NAT) and link-local space, which
// the host's own network and neighbours sit in.
var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// knownDestinations are the addresses inside privateRanges that a Machine's
// packet may still be sent to, as far as the private-range drop goes: the
// node's own Machine prefixes, the tap's gateway and the resolvers the Machine
// is told, the egress gateway's address (Config.Gateway), the prefixes of the
// cluster's other nodes (network.no_masquerade), and what the operator opened
// (network.allow_prefixes). The Machine's policy still decides which of them
// it reaches.
func (c Config) knownDestinations() []netip.Prefix {
	known := []netip.Prefix{c.IPv4Prefix, c.IPv6Prefix}
	if c.IPv4Gateway.IsValid() {
		known = append(known, netip.PrefixFrom(c.IPv4Gateway, 32))
	}
	if c.IPv6Prefix.IsValid() {
		known = append(known, netip.PrefixFrom(linkLocalGateway, 128))
	}
	for _, r := range c.Resolvers {
		known = append(known, netip.PrefixFrom(r, r.BitLen()))
	}
	if c.Gateway.On() {
		known = append(known, netip.PrefixFrom(c.Gateway.Address, 32))
	}
	known = append(known, c.NoMasquerade...)
	return append(known, c.AllowPrefixes...)
}

// addPrivateRangeDrops adds, to the forward and input chains, one drop for
// each private range of a family the node serves. It drops the first packet of
// a connection a Machine's tap sends towards that range and out of the node
// (forward) or to the host itself (input), unless the destination is one the
// node knows. Replies of a connection the Machine's ingress policy admitted
// are not new, so they pass. A range an exception covers whole needs no rule.
// These rules come before every Machine's jump, so no policy rule, however
// wide, opens what they drop.
func (n *Network) addPrivateRangeDrops(c *nftables.Conn, t tables, forward, input *nftables.Chain) {
	fromTap := join(iifnameStarting(tapPrefix), ctStateIs(expr.CtStateBitNEW))
	known := n.cfg.knownDestinations()
	for _, r := range privateRanges {
		if (r.Addr().Is4() && !n.cfg.IPv4Prefix.IsValid()) || (r.Addr().Is6() && !n.cfg.IPv6Prefix.IsValid()) {
			continue
		}
		except, covered := exceptionsIn(r, known)
		if covered {
			continue
		}
		where := join(nfprotoIs(familyOf(r.Addr())), addrIn(r, true), except)
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: forward,
			Exprs: join(fromTap, oifnameNotStarting(tapPrefix), where, verdict(expr.VerdictDrop)),
		})
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: input,
			Exprs: join(fromTap, where, verdict(expr.VerdictDrop)),
		})
	}
}

// exceptionsIn is the match that leaves out of the range every known prefix
// inside it, and whether one known prefix holds the whole range.
func exceptionsIn(r netip.Prefix, known []netip.Prefix) (except []expr.Any, covered bool) {
	for _, k := range known {
		if !k.IsValid() || k.Addr().Is4() != r.Addr().Is4() || !k.Overlaps(r) {
			continue
		}
		if k.Bits() <= r.Bits() {
			return nil, true
		}
		except = append(except, addrOutside(k, true)...)
	}
	return except, false
}

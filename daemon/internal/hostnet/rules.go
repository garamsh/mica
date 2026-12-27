package hostnet

import (
	"fmt"
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The inet table's base chains, shared by every Machine.
const (
	chainForward     = "forward"
	chainInput       = "input"
	chainOutput      = "output"
	chainPostrouting = "postrouting"
	// chainPrerouting and chainGateway are the inet table's when the node
	// sends its Machines to an egress gateway (Config.Gateway).
	chainPrerouting = "prerouting"
	chainGateway    = "gateway"
)

// Ethertypes and protocol numbers the rules name.
const (
	etherIPv4 = unix.ETH_P_IP
	etherARP  = unix.ETH_P_ARP
	etherIPv6 = unix.ETH_P_IPV6

	icmpv6NeighbourSolicit = 135
	icmpv6NeighbourAdvert  = 136
	icmpv6MLDv1First       = 130 // listener query, up to the redirect at 137
	icmpv6Redirect         = 137
	icmpv6MLDv2Report      = 143
)

// smtpPort is the port the gateway reaches for no workspace's internet, so the
// node sends nothing to it either.
const smtpPort = 25

type tables struct {
	netdev, inet *nftables.Table
	// tap starts the name of every tap of the daemon, which the rules that
	// concern all of its Machines match by.
	tap string
}

// tables are the daemon's two tables, named as its taps start. The table a
// daemon owns is two kernel tables of one name: nftables gives a table one
// family, and ADR 0012 puts a netdev chain at each tap and inet chains for the
// policy. Both are created, replaced and changed in one transaction, and
// neither carries the owner flag, so they outlive the process.
func (nm names) tables() tables {
	return tables{
		netdev: &nftables.Table{Family: nftables.TableFamilyNetdev, Name: nm.tap},
		inet:   &nftables.Table{Family: nftables.TableFamilyINet, Name: nm.tap},
		tap:    nm.tap,
	}
}

func (t tables) inetChain(name string) *nftables.Chain {
	return &nftables.Chain{Table: t.inet, Name: name}
}

// egressChain and ingressChain are the Machine's policy chains in the inet
// table: what its packets may send, and what may be sent to it.
func egressChain(tap string) string  { return "eg_" + tap }
func ingressChain(tap string) string { return "in_" + tap }

// addBase adds the tables, the base chains and the rules that do not belong to
// one Machine: the VMM users' output drop (ADR 0015), the accept of the
// client's marked connections to its Machines (ADR 0200), the drop of a Machine's new
// connections to private ranges (ADR 0114) and the masquerade of
// what leaves the node (ADR 0011). Adding a table that exists changes nothing.
func (n *Network) addBase(c *nftables.Conn, t tables) {
	c.AddTable(t.netdev)
	c.AddTable(t.inet)
	filter := func(name string, hook *nftables.ChainHook) *nftables.Chain {
		return c.AddChain(&nftables.Chain{
			Table: t.inet, Name: name, Type: nftables.ChainTypeFilter,
			Hooknum: hook, Priority: nftables.ChainPriorityFilter, Policy: &policyAccept,
		})
	}
	forward := filter(chainForward, nftables.ChainHookForward)
	input := filter(chainInput, nftables.ChainHookInput)
	output := filter(chainOutput, nftables.ChainHookOutput)
	post := c.AddChain(&nftables.Chain{
		Table: t.inet, Name: chainPostrouting, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
	})

	r := n.cfg.VMMUIDRange
	c.AddRule(&nftables.Rule{
		Table: t.inet, Chain: output,
		Exprs: join(skuidIn(r.First, r.First+r.Count-1), verdict(expr.VerdictDrop)),
	})
	// The client's own connection to a port of a Machine, such as a Pod's
	// port-forward the node agent passes on, is admitted whatever the
	// Machine's ingress policy says (ADR 0200). It follows the VMM users' drop
	// and comes before every Machine's jump to its ingress chain.
	if m := n.cfg.ClientMark; m != 0 {
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: output,
			Exprs: join(oifnameStarting(t.tap), l4protoIs(unix.IPPROTO_TCP), markHas(m), verdict(expr.VerdictAccept)),
		})
	}
	if n.cfg.Gateway.On() {
		n.addGateway(c, t)
	}
	n.addPrivateRangeDrops(c, t, forward, input)
	// An accept ends the chain, so a destination in a no-masquerade prefix
	// skips the masquerade rules below it.
	for _, p := range n.cfg.NoMasquerade {
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: post,
			Exprs: join(nfprotoIs(familyOf(p.Addr())), addrIn(p, true), verdict(expr.VerdictAccept)),
		})
	}
	// What goes out of another Machine's tap is routed, not translated: that is
	// a routed prefix of that Machine (ADR 0061), whose source the guest must see.
	for _, p := range []netip.Prefix{n.cfg.IPv4Prefix, n.cfg.IPv6Prefix} {
		if !p.IsValid() {
			continue
		}
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: post,
			Exprs: join(nfprotoIs(familyOf(p.Addr())), addrIn(p, false), addrOutside(p, true), oifnameNotStarting(t.tap), []expr.Any{&expr.Masq{}}),
		})
	}
}

// addGateway adds what sends the node's Machines to the egress gateway (ADR
// 0118 item 7): the translation of their TCP 80 and 443 and their port 53 to
// the gateway's listeners, with a TCP port of the gateway's set the rest of
// their TCP but port 25 to it (ADR 0231), and the chain each Machine's packets
// meet before its policy, which admits the gateway's ports and drops every
// other protocol of the Machine's and its IPv6, and, with that port set, port
// 25 and the rest of the TCP of the connections the Machine opens. The
// translation is of a connection's first packet alone, so the answers of a
// connection made to a Machine are not translated, nor dropped.
func (n *Network) addGateway(c *nftables.Conn, t tables) {
	g := n.cfg.Gateway
	pre := c.AddChain(&nftables.Chain{
		Table: t.inet, Name: chainPrerouting, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	fromTap := join(iifnameStarting(t.tap), nfprotoIs(unix.NFPROTO_IPV4))
	for _, r := range []struct {
		proto    byte
		port, to uint16
	}{
		{unix.IPPROTO_TCP, 80, g.HTTPPort},
		{unix.IPPROTO_TCP, 443, g.TLSPort},
		{unix.IPPROTO_UDP, 53, g.DNSPort},
		{unix.IPPROTO_TCP, 53, g.DNSPort},
	} {
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: pre,
			Exprs: join(fromTap, l4protoIs(r.proto), portIn(r.port, r.port), dnatTo(g.Address, r.to)),
		})
	}

	// The rules above end the chain for what they translate. What is sent to
	// the gateway's address is left as it is: the proxy, the LLM listener and,
	// at any other port, nothing.
	if g.TCPPort != 0 {
		c.AddRule(&nftables.Rule{
			Table: t.inet, Chain: pre,
			Exprs: join(fromTap, l4protoIs(unix.IPPROTO_TCP), addrNot(g.Address, true), portNot(smtpPort), dnatTo(g.Address, g.TCPPort)),
		})
	}

	gw := c.AddChain(&nftables.Chain{Table: t.inet, Name: chainGateway})
	add := func(exprs ...[]expr.Any) { c.AddRule(&nftables.Rule{Table: t.inet, Chain: gw, Exprs: join(exprs...)}) }
	toGateway := join(nfprotoIs(unix.NFPROTO_IPV4), addrIs(g.Address, true))
	accept, drop := verdict(expr.VerdictAccept), verdict(expr.VerdictDrop)
	if g.TCPPort != 0 {
		add(l4protoIs(unix.IPPROTO_TCP), portIn(smtpPort, smtpPort), drop)
	}
	for _, p := range g.tcpPorts() {
		add(toGateway, l4protoIs(unix.IPPROTO_TCP), portIn(p, p), accept)
	}
	add(toGateway, l4protoIs(unix.IPPROTO_UDP), portIn(g.DNSPort, g.DNSPort), accept)
	add(nfprotoIs(unix.NFPROTO_IPV6), drop)
	// What is left of the TCP of a connection the Machine opens was not
	// translated: one that another table kept out of connection tracking, one
	// made before the listener was set, and one to the gateway's address at a
	// port it does not listen on. None of it leaves by the policy.
	if g.TCPPort != 0 {
		add(l4protoIs(unix.IPPROTO_TCP), ctStateIs(expr.CtStateBitUNTRACKED), drop)
		add(l4protoIs(unix.IPPROTO_TCP), ctDirectionIsOriginal(), drop)
	}
	// Whatever is left that is not TCP, UDP and ICMP among it, has no way
	// through the gateway.
	add(l4protoNot(unix.IPPROTO_TCP), drop)
}

// machinePlan is everything one Machine adds to the kernel: its chains, then
// the rules in them and the jumps to them from the base chains.
type machinePlan struct {
	chains []*nftables.Chain
	rules  []*nftables.Rule
}

func (p *machinePlan) rule(t *nftables.Table, chain *nftables.Chain, tag string, exprs []expr.Any) {
	r := &nftables.Rule{Table: t, Chain: chain, Exprs: exprs}
	if tag != "" {
		r.UserData = []byte(tag)
	}
	p.rules = append(p.rules, r)
}

// plan makes the chains and rules of the Machine. It touches no kernel, so a
// policy it cannot express is refused before anything changes.
func (t tables) plan(m machineNet) (*machinePlan, error) {
	p := &machinePlan{}

	tapChain := &nftables.Chain{
		Table: t.netdev, Name: m.tap, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookIngress, Priority: nftables.ChainPriorityFilter,
		Device: m.tap, Policy: &policyDrop,
	}
	eg := &nftables.Chain{Table: t.inet, Name: egressChain(m.tap)}
	in := &nftables.Chain{Table: t.inet, Name: ingressChain(m.tap)}
	p.chains = []*nftables.Chain{tapChain, eg, in}

	p.tapRules(t, tapChain, m)
	if err := p.policyRules(t, eg, in, m.policy); err != nil {
		return nil, err
	}
	p.baseRules(t, m)
	return p, nil
}

// policyRules are the rules of the Machine's egress and ingress chains, which
// hold its policy and nothing else, so that a replaced policy is these chains'
// rules made again (ADR 0163).
func (p *machinePlan) policyRules(t tables, eg, in *nftables.Chain, policy machine.NetworkPolicy) error {
	for _, side := range []struct {
		chain  *nftables.Chain
		rules  []machine.NetworkRule
		egress bool
	}{{eg, policy.Egress, true}, {in, policy.Ingress, false}} {
		// A packet the policy allows leaves the chain and the jump that
		// reached it, so the other Machine's chain in the forward chain is
		// still looked at whichever jump comes first; the base chains accept it.
		matched := verdict(expr.VerdictReturn)
		p.rule(t.inet, side.chain, "", join(ctStateIs(expr.CtStateBitINVALID), verdict(expr.VerdictDrop)))
		p.rule(t.inet, side.chain, "", join(ctStateIs(expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED), matched))
		for _, r := range side.rules {
			matches, err := ruleMatches(r, side.egress)
			if err != nil {
				return err
			}
			for _, match := range matches {
				p.rule(t.inet, side.chain, "", join(match, matched))
			}
		}
		p.rule(t.inet, side.chain, "", verdict(expr.VerdictDrop))
	}
	return nil
}

// tapRules is the check at the tap (ADR 0012): the Machine's frames, by family
// the Machine holds, and nothing else. The chain's policy drops the rest.
func (p *machinePlan) tapRules(t tables, chain *nftables.Chain, m machineNet) {
	add := func(parts ...[]expr.Any) {
		p.rule(t.netdev, chain, "", join(etherSaddrIs(m.mac), join(parts...)))
	}
	accept := verdict(expr.VerdictAccept)
	if m.ip4.IsValid() {
		arp := func(parts ...[]expr.Any) []expr.Any {
			return join(etherTypeIs(etherARP),
				arpField(0, be16(1)),          // Ethernet
				arpField(2, be16(etherIPv4)),  // of IPv4 addresses
				arpField(4, []byte{6}),        // hardware address length
				arpField(5, []byte{4}),        // protocol address length
				arpField(8, m.mac),            // sender hardware address
				arpField(14, m.ip4.AsSlice()), // sender protocol address
				join(parts...))
		}
		add(arp(arpField(6, be16(1)), arpField(24, m.gw4.AsSlice())), accept) // a request for the gateway
		add(arp(arpField(6, be16(2))), accept)                                // a reply
		add(etherTypeIs(etherIPv4), addrIs(m.ip4, false), accept)
	}
	// A routed prefix is the Machine's own as a source, from this tap only
	// (ADR 0061). A frame of a family the Machine holds no address in cannot
	// carry one, because the node serves only the families it gave addresses.
	for _, rp := range m.routed {
		if rp.Addr().Is4() {
			add(etherTypeIs(etherIPv4), addrIn(rp, false), accept)
		}
	}
	if m.ip6.IsValid() {
		v6 := etherTypeIs(etherIPv6)
		icmpv6 := l4protoIs(unix.IPPROTO_ICMPV6)
		sources := []netip.Addr{m.ip6, m.ll6}
		for _, src := range sources {
			add(v6, addrIs(src, false), icmpv6, icmpv6TypeIn(icmpv6NeighbourSolicit, icmpv6NeighbourAdvert), ip6Hoplimit255(), accept)
		}
		// Router advertisements, redirects and router solicitations, MLD,
		// and neighbour discovery that did not pass above.
		add(v6, icmpv6, icmpv6TypeIn(icmpv6MLDv1First, icmpv6Redirect), verdict(expr.VerdictDrop))
		add(v6, icmpv6, icmpv6TypeIn(icmpv6MLDv2Report, icmpv6MLDv2Report), verdict(expr.VerdictDrop))
		for _, src := range sources {
			add(v6, addrIs(src, false), accept)
		}
		for _, rp := range m.routed {
			if rp.Addr().Is6() {
				add(v6, addrIn(rp, false), accept)
			}
		}
	}
}

// arpField matches a field of the ARP header, which starts the network header.
func arpField(offset uint32, data []byte) []expr.Any {
	return []expr.Any{payload(expr.PayloadBaseNetworkHeader, offset, uint32(len(data))), cmp(expr.CmpOpEq, data)}
}

// baseRules are the jumps from the base chains to the Machine's chains, each
// tagged with the tap so that removal finds them.
func (p *machinePlan) baseRules(t tables, m machineNet) {
	tag := m.tap
	eg, in := egressChain(m.tap), ingressChain(m.tap)
	from, to := iifnameIs(m.tap), oifnameIs(m.tap)
	accept := verdict(expr.VerdictAccept)

	// The gateway's chain comes before the policy's, so a policy cannot open
	// what the gateway takes or drops.
	if m.viaGateway {
		p.rule(t.inet, t.inetChain(chainForward), tag, join(from, jump(chainGateway)))
	}
	p.rule(t.inet, t.inetChain(chainForward), tag, join(from, jump(eg)))
	p.rule(t.inet, t.inetChain(chainForward), tag, join(to, jump(in)))

	// Neighbour discovery is untracked, so no connection state admits it. It
	// passes between the host and the Machine, and nothing else untracked does.
	nd := func(dir []expr.Any) []expr.Any {
		return join(dir, nfprotoIs(unix.NFPROTO_IPV6), l4protoIs(unix.IPPROTO_ICMPV6),
			icmpv6TypeIn(icmpv6NeighbourSolicit, icmpv6NeighbourAdvert), ip6Hoplimit255(), accept)
	}
	if m.ip6.IsValid() {
		p.rule(t.inet, t.inetChain(chainInput), tag, nd(from))
	}
	if m.viaGateway {
		p.rule(t.inet, t.inetChain(chainInput), tag, join(from, jump(chainGateway)))
	}
	p.rule(t.inet, t.inetChain(chainInput), tag, join(from, jump(eg)))
	p.rule(t.inet, t.inetChain(chainInput), tag, join(from, accept))

	if m.ip6.IsValid() {
		p.rule(t.inet, t.inetChain(chainOutput), tag, nd(to))
	}
	p.rule(t.inet, t.inetChain(chainOutput), tag, join(to, jump(in)))
	p.rule(t.inet, t.inetChain(chainOutput), tag, join(to, accept))

	// What leaves the node from a routed prefix is masqueraded as what leaves
	// from the Machine's address is (ADR 0049, ADR 0061), but not what goes to
	// another Machine's tap, which the node routes and does not translate. The
	// rules follow the base chain's no-masquerade accepts.
	for _, rp := range m.routed {
		node := m.node4
		if rp.Addr().Is6() {
			node = m.node6
		}
		p.rule(t.inet, t.inetChain(chainPostrouting), tag,
			join(nfprotoIs(familyOf(rp.Addr())), addrIn(rp, false), addrOutside(node, true), oifnameNotStarting(t.tap), []expr.Any{&expr.Masq{}}))
	}
}

// add queues the plan in the order the kernel needs: a chain before its rules.
func (p *machinePlan) add(c *nftables.Conn) {
	for _, ch := range p.chains {
		c.AddChain(ch)
	}
	for _, r := range p.rules {
		c.AddRule(r)
	}
}

// ruleMatches are the matches of one policy rule, as one per port range, or
// one for a rule with no ports. An egress rule matches the destination, an
// ingress rule the source.
func ruleMatches(r machine.NetworkRule, egress bool) ([][]expr.Any, error) {
	if !r.Prefix.IsValid() {
		return nil, fmt.Errorf("a network rule has no valid prefix")
	}
	v4 := r.Prefix.Addr().Is4()
	var proto []expr.Any
	switch r.Protocol {
	case machine.ProtocolAny:
	case machine.ProtocolTCP:
		proto = l4protoIs(unix.IPPROTO_TCP)
	case machine.ProtocolUDP:
		proto = l4protoIs(unix.IPPROTO_UDP)
	case machine.ProtocolICMP:
		if !v4 {
			return nil, fmt.Errorf("ICMP rule %s needs an IPv4 prefix", r.Prefix)
		}
		proto = l4protoIs(unix.IPPROTO_ICMP)
	case machine.ProtocolICMPv6:
		if v4 {
			return nil, fmt.Errorf("ICMPv6 rule %s needs an IPv6 prefix", r.Prefix)
		}
		proto = l4protoIs(unix.IPPROTO_ICMPV6)
	default:
		return nil, fmt.Errorf("rule %s has an unknown protocol", r.Prefix)
	}
	if len(r.Ports) > 0 && r.Protocol != machine.ProtocolTCP && r.Protocol != machine.ProtocolUDP {
		return nil, fmt.Errorf("rule %s sets ports on a protocol that has none", r.Prefix)
	}
	where := join(nfprotoIs(familyOf(r.Prefix.Addr())), addrIn(r.Prefix, egress), proto)
	if len(r.Ports) == 0 {
		return [][]expr.Any{where}, nil
	}
	var out [][]expr.Any
	for _, pr := range r.Ports {
		if pr.First < 1 || pr.First > pr.Last {
			return nil, fmt.Errorf("rule %s has the port range %d-%d", r.Prefix, pr.First, pr.Last)
		}
		out = append(out, join(where, portIn(pr.First, pr.Last)))
	}
	return out, nil
}

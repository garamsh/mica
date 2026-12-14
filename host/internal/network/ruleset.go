package network

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/wire"
)

// setName is the nftables set of a network. A network's name is a DNS label, which has no
// underscore, so the mapping is one to one.
func setName(network string) string { return "net_" + strings.ReplaceAll(network, "-", "_") }

// elements returns the prefixes with each one that another contains removed, sorted: nftables
// refuses overlapping intervals in one set.
func elements(in []netip.Prefix) []string {
	var out []netip.Prefix
	for _, p := range in {
		p = p.Masked()
		covered := false
		for _, q := range in {
			q = q.Masked()
			if q != p && q.Bits() <= p.Bits() && q.Contains(p.Addr()) {
				covered = true
				break
			}
		}
		if !covered && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	s := make([]string, len(out))
	for i, p := range sortedPrefixes(out) {
		s[i] = elementText(p)
	}
	return s
}

// elementText writes a /32 as the address, which is how nft prints it.
func elementText(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

// Ruleset returns the nftables script that replaces the host's table "naru": one atomic
// `nft -f` run. Each network is a set of its prefix, its local members and its remote members. The
// forward chain drops by default; it accepts the replies of a flow that was allowed, a network's
// traffic inside its set, a network's traffic to the egress, and the management plane's traffic to a
// network's API endpoint, and a proxy host's mesh address to a tap. A network's traffic to another
// network's set, to the management prefix, from a tap with a source no local member and no Machine
// holds, and from another host's mesh address is dropped and counted by a rule of its own. A
// Machine's traffic leaves by the egress, and to a network, the management prefix or a forbidden
// prefix is dropped and counted. The chain machine_limits holds each Machine to its egress limits,
// and the output chain drops the egress gateway's connections to a mail port (ADR 0105).
// The input chain drops and counts a new connection from a tap, or from a network's member
// arriving by the tunnel, to any address of the host, and one to an exposure's address but to a
// port the host serves the exposure on itself.
func Ruleset(c Config) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	line("add table inet naru")
	line("delete table inet naru")
	line("table inet naru {")
	leasedSet(c, line)

	nets := sortedNetworks(c.Networks)
	local := map[string][]netip.Prefix{}
	var all, members []netip.Prefix
	for _, n := range nets {
		set := append([]netip.Prefix{n.Prefix}, n.Remote...)
		for _, m := range c.Members {
			if m.Network != n.Name {
				continue
			}
			set = append(set, netip.PrefixFrom(m.Address, 32))
			members = append(members, netip.PrefixFrom(m.Address, 32))
		}
		local[n.Name] = set
		all = append(all, set...)
	}
	typedSet := func(name, typ string, in []netip.Prefix) {
		line("\tset %s {", name)
		line("\t\ttype %s", typ)
		line("\t\tflags interval")
		line("\t\telements = { %s }", strings.Join(elements(in), ", "))
		line("\t}")
	}
	set := func(name string, in []netip.Prefix) { typedSet(name, "ipv4_addr", in) }
	for _, n := range nets {
		set(setName(n.Name), local[n.Name])
	}
	if len(nets) > 0 {
		set("networks", all)
	}
	if c.TapPrefix != "" && len(members) > 0 {
		set("members", members)
	}
	hosts, proxies := meshes(c.Peers)
	pool := c.MeshPool.IsValid()
	guard := c.TapPrefix != "" && (pool || len(hosts) > 0)
	if guard && !pool {
		set("mesh_hosts", hosts)
	}
	if guard && len(proxies) > 0 {
		set("mesh_proxies", proxies)
	}
	machines := c.machines()
	if c.TapPrefix != "" && len(machines) > 0 {
		set("machines", machines)
		forbidden4, forbidden6 := c.forbidden()
		if len(forbidden4) > 0 {
			set("forbidden", forbidden4)
		}
		if len(forbidden6) > 0 {
			typedSet("forbidden6", "ipv6_addr", forbidden6)
		}
		limitSets(c, line)
	}

	line("\tchain input {")
	line("\t\ttype filter hook input priority 0; policy accept;")
	line("\t\tct state established,related accept")
	if c.Gateway.IsValid() {
		if c.TapPrefix != "" && len(machines) > 0 {
			line("\t\tiifname \"%s*\" ip saddr @machines ip daddr %s tcp dport { %s, %s } accept comment \"a Machine to the gateway\"", c.TapPrefix, c.Gateway, wire.EgressPort, wire.LLMPort)
		}
		line("\t\tip daddr %s tcp dport { %s, %s } counter drop comment \"the gateway from no Machine\"", c.Gateway, wire.EgressPort, wire.LLMPort)
	}
	if c.TapPrefix != "" {
		line("\t\tiifname \"%s*\" counter drop comment \"microVM to the host\"", c.TapPrefix)
	}
	for _, n := range nets {
		line("\t\tip saddr @%s counter drop comment \"%s to the host\"", setName(n.Name), n.Name)
	}
	exposureInput(c, line)
	line("\t}")

	if c.Gateway.IsValid() {
		line("\tchain output {")
		line("\t\ttype filter hook output priority 0; policy accept;")
		line("\t\tmeta skuid %d tcp dport { %s } counter drop comment \"the gateway to a mail port\"", wire.EgressUID, mailPortList())
		line("\t}")
	}
	if c.TapPrefix != "" && len(machines) > 0 {
		machineLimits(c, line)
	}

	line("\tchain forward {")
	line("\t\ttype filter hook forward priority 0; policy drop;")
	line("\t\tct state established,related accept")
	exposureForward(c, line)
	if c.TapPrefix != "" {
		own := ""
		if len(members) > 0 {
			own += " ip saddr != @members"
		}
		if len(machines) > 0 {
			own += " ip saddr != @machines"
		}
		line("\t\tiifname \"%s*\"%s counter drop comment \"forged source\"", c.TapPrefix, own)
		if len(machines) > 0 {
			machineForward(c, len(nets) > 0, line)
		}
	}
	// Of the hosts' own addresses on the mesh, only a proxy's reaches a microVM, and only through
	// its tap (naru ADR 0119); the rest of the mesh pool, or of the peers' addresses when orch declared no
	// pool, is dropped and counted. A network's members never have a mesh address, so the rules
	// below are not reached by them.
	if guard {
		if len(proxies) > 0 {
			line("\t\tip saddr @mesh_proxies oifname \"%s*\" accept comment \"a proxy to a microVM\"", c.TapPrefix)
		}
		if pool {
			line("\t\tip saddr %s counter drop comment \"a host to a microVM\"", c.MeshPool)
		} else {
			line("\t\tip saddr @mesh_hosts counter drop comment \"a host to a microVM\"")
		}
	}
	for _, n := range nets {
		if c.Management.IsValid() && n.Endpoint.IsValid() {
			line("\t\tip saddr %s ip daddr %s accept comment \"management to %s's API endpoint\"", c.Management, n.Endpoint, n.Name)
		}
	}
	for _, n := range nets {
		s := setName(n.Name)
		line("\t\tip saddr @%s ip daddr @%s accept comment \"%s inside its set\"", s, s, n.Name)
		line("\t\tip saddr @%s ip daddr @networks counter drop comment \"%s to another network\"", s, n.Name)
		if c.Management.IsValid() {
			line("\t\tip saddr @%s ip daddr %s counter drop comment \"%s to management\"", s, c.Management, n.Name)
		}
		if c.Egress != "" {
			line("\t\tip saddr @%s oifname \"%s\" accept comment \"%s egress\"", s, c.Egress, n.Name)
		}
	}
	line("\t}")
	exposureRules(c, line)
	line("}")
	return b.String()
}

// meshes are the peers' mesh addresses, and those of the peers that run a proxy.
func meshes(peers []Peer) (hosts, proxies []netip.Prefix) {
	for _, p := range peers {
		if !p.Mesh.IsValid() {
			continue
		}
		a := netip.PrefixFrom(p.Mesh, 32)
		hosts = append(hosts, a)
		if p.Proxy {
			proxies = append(proxies, a)
		}
	}
	return hosts, proxies
}

// exposureInput writes the rules of the input chain that keep an exposure's address from reaching
// the host's own services, which listen on every address (hostd's API among them): only the ports
// the host serves the exposure on itself are accepted, a PROXY protocol port and a proxy
// exposure's redirect targets, and every other flow to the address is dropped and counted. A
// forwarded port is DNATed to a backend before the chain, so it is not seen here.
func exposureInput(c Config, line func(string, ...any)) {
	if c.LAN == "" || len(c.Exposures) == 0 {
		return
	}
	var addrs []netip.Addr
	for _, e := range sortedExposures(c.Exposures) {
		addrs = append(addrs, e.Address)
		for _, port := range e.served(c.Proxy) {
			line("\t\tip daddr %s tcp dport %d accept comment \"%s:%d served by the host\"", e.Address, port, e.Address, port)
		}
	}
	line("\t\tip daddr { %s } counter drop comment \"an exposure's address to the host\"", addrList(addrs))
}

// exposureForward writes the rules of the forward chain that let the LAN reach the backend ports
// of the exposures, and nothing else: one rule per forwarded port, from the LAN interface, to that
// exposure's backends, for a flow the DNAT made.
func exposureForward(c Config, line func(string, ...any)) {
	if c.LAN == "" {
		return
	}
	for _, e := range sortedExposures(c.Exposures) {
		for _, p := range e.forwarded() {
			line("\t\tiifname \"%s\" ip daddr { %s } %s dport %d ct status dnat ct original ip daddr @leased ct state new accept comment \"%s:%d\"", c.LAN, addrList(e.Backends), nftProtocol(p.Protocol), p.BackendPort, e.Address, p.Port)
		}
	}
}

// exposureRules writes the chains that forward the LAN's traffic to the exposures' backends (ADR
// 0085 item 6): a DNAT that picks a backend at random and a source NAT so the reply returns by this
// host.
func exposureRules(c Config, line func(string, ...any)) {
	if c.LAN == "" {
		return
	}
	var forwarded, toProxy []Exposure
	for _, e := range sortedExposures(c.Exposures) {
		switch {
		case e.ToProxy:
			toProxy = append(toProxy, e)
		case len(e.forwarded()) > 0:
			forwarded = append(forwarded, e)
		}
	}
	if len(forwarded) == 0 && len(toProxy) == 0 {
		return
	}
	line("\tchain exposure_dnat {")
	line("\t\ttype nat hook prerouting priority dstnat; policy accept;")
	for _, e := range forwarded {
		for _, p := range e.forwarded() {
			line("\t\tiifname \"%s\" ip daddr %s ip daddr @leased %s dport %d dnat ip to numgen random mod %d map { %s } comment \"%s\"",
				c.LAN, e.Address, nftProtocol(p.Protocol), p.Port, len(e.Backends), backendMap(e.Backends, p.BackendPort), e.Network)
		}
	}
	// A proxy exposure's address is the host's own, so its ports go to the host's mvm-proxy by a
	// redirect, delivered locally and forwarded nowhere (naru ADR 0112 item 8).
	for _, e := range toProxy {
		for _, p := range e.Ports {
			line("\t\tiifname \"%s\" ip daddr %s ip daddr @leased tcp dport %d redirect to :%d comment \"proxy exposure\"",
				c.LAN, e.Address, p.Port, c.Proxy.target(p.Port))
		}
	}
	line("\t}")
	if len(forwarded) == 0 {
		return
	}
	line("\tchain exposure_snat {")
	line("\t\ttype nat hook postrouting priority srcnat; policy accept;")
	// Only a flow to a leased address is source-NATed, not every flow the DNAT of this table made.
	line("\t\tiifname \"%s\" ct status dnat ct original ip daddr @leased masquerade", c.LAN)
	line("\t}")
}

// nftProtocol is the nft keyword of a protocol. Validate admits no other protocol into the table.
func nftProtocol(p wire.Protocol) string {
	switch p {
	case wire.ProtocolTCP:
		return "tcp"
	case wire.ProtocolUDP:
		return "udp"
	}
	panic(fmt.Sprintf("protocol %q reached the ruleset unvalidated", p))
}

func addrList(in []netip.Addr) string {
	s := make([]string, len(in))
	for i, a := range in {
		s[i] = a.String()
	}
	return strings.Join(s, ", ")
}

// backendMap is the map a numgen picks from: number i is backend i at the BackendPort.
func backendMap(backends []netip.Addr, backendPort int) string {
	s := make([]string, len(backends))
	for i, a := range backends {
		s[i] = fmt.Sprintf("%d : %s . %d", i, a, backendPort)
	}
	return strings.Join(s, ", ")
}

// leasedSet writes the set of the leased addresses that DNAT forwards or redirects to the proxy.
// Each element has the time its lease has left as its timeout, so the host stops forwarding an
// address whose lease is not renewed even when hostd has stopped. With no LAN interface there is
// no set.
func leasedSet(c Config, line func(string, ...any)) {
	if c.LAN == "" {
		return
	}
	line("\tset leased {")
	line("\t\ttype ipv4_addr; flags timeout;")
	if el := leasedElements(c); el != "" {
		line("\t\telements = { %s }", el)
	}
	line("\t}")
}

// leasedElements lists the leased addresses that DNAT forwards or redirects, each with the whole
// seconds its lease has left, at least one.
func leasedElements(c Config) string {
	var s []string
	for _, e := range sortedExposures(c.Exposures) {
		if len(e.forwarded()) == 0 && !e.ToProxy {
			continue
		}
		left := int((e.Deadline.Sub(c.At) + time.Second - 1) / time.Second)
		s = append(s, fmt.Sprintf("%s timeout %ds", e.Address, max(left, 1)))
	}
	return strings.Join(s, ", ")
}

// leasedRefresh is the script that sets the time left of every leased address again, in one atomic
// run, and changes no rule.
func leasedRefresh(c Config) string {
	if c.LAN == "" {
		return ""
	}
	out := "flush set inet naru leased\n"
	if el := leasedElements(c); el != "" {
		out += "add element inet naru leased { " + el + " }\n"
	}
	return out
}

// machineForward writes the forward chain's rules for the host's Machines: from a tap, past the
// forged-source rule, a Machine reaches no network, no management and no forbidden prefix, and
// leaves by the egress.
func machineForward(c Config, nets bool, line func(string, ...any)) {
	if nets {
		line("\t\tiifname \"%s*\" ip saddr @machines ip daddr @networks counter drop comment \"a Machine to a network\"", c.TapPrefix)
	}
	if c.Management.IsValid() {
		line("\t\tiifname \"%s*\" ip saddr @machines ip daddr %s counter drop comment \"a Machine to management\"", c.TapPrefix, c.Management)
	}
	forbidden4, forbidden6 := c.forbidden()
	if len(forbidden4) > 0 {
		line("\t\tiifname \"%s*\" ip saddr @machines ip daddr @forbidden counter drop comment \"a Machine to a forbidden prefix\"", c.TapPrefix)
	}
	if len(forbidden6) > 0 {
		line("\t\tiifname \"%s*\" ip6 daddr @forbidden6 counter drop comment \"a Machine to a forbidden prefix\"", c.TapPrefix)
	}
	if c.Egress != "" {
		line("\t\tiifname \"%s*\" ip saddr @machines oifname \"%s\" accept comment \"a Machine's egress\"", c.TapPrefix, c.Egress)
	}
}

// forbidden splits the forbidden prefixes by family, IPv4 and IPv6, each set of its own type.
func (c Config) forbidden() (v4, v6 []netip.Prefix) {
	for _, p := range c.Forbidden {
		if p.Addr().Is4() {
			v4 = append(v4, p)
		} else {
			v6 = append(v6, p)
		}
	}
	return v4, v6
}

// machines are the Machines' addresses as /32s, sorted, with any a network's member holds left out.
func (c Config) machines() []netip.Prefix {
	var out []netip.Prefix
	for _, m := range c.limited() {
		out = append(out, netip.PrefixFrom(m.Address, 32))
	}
	return sortedPrefixes(out)
}

// limited are the Machines no network's member holds, sorted by address, each with the limits it is
// held to: its own, filled and bounded by the host's. An address listed twice keeps its first.
func (c Config) limited() []Machine {
	member := map[netip.Addr]bool{}
	for _, m := range c.Members {
		member[m.Address] = true
	}
	var out []Machine
	for _, m := range c.Machines {
		if !member[m.Address] {
			member[m.Address] = true
			out = append(out, Machine{Address: m.Address, Limits: m.Limits.resolve(c.Limits, c.MaxLimits)})
		}
	}
	slices.SortFunc(out, func(a, b Machine) int { return a.Address.Compare(b.Address) })
	return out
}

// mailPorts are the ports of mail submission and relay, which no Machine reaches (ADR 0105 item 1).
var mailPorts = []int{25, 465, 587}

func mailPortList() string {
	s := make([]string, len(mailPorts))
	for i, p := range mailPorts {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ", ")
}

// byLimit groups the Machines' addresses by the value of one of their limits, leaving out those it
// is zero for, which have no limit of that kind; the values come in ascending order.
func byLimit(ms []Machine, of func(Limits) uint32) ([]uint32, map[uint32][]netip.Addr) {
	groups := map[uint32][]netip.Addr{}
	for _, m := range ms {
		if v := of(m.Limits); v != 0 {
			groups[v] = append(groups[v], m.Address)
		}
	}
	return slices.Sorted(maps.Keys(groups)), groups
}

func connections(l Limits) uint32 { return l.Connections }
func bandwidth(l Limits) uint32   { return l.BandwidthMbps }

// The dynamic sets whose elements count, by a Machine's address, its packets the chain machine_limits
// dropped: to a mail port, and past the connections it may hold open (ADR 0107 item 2).
const (
	TriesMail        = "mail_tries"
	TriesConnections = "connection_tries"
)

// limitSets writes the dynamic sets the limits count in: the two sets of tries, and for each number
// of connections a Machine is held to, a set whose elements count the connections of one Machine's
// address, and for each rate, a set whose elements meter one Machine's packets. A metered element no packet has renewed
// for a minute lapses, and its Machine starts again with a full burst.
func limitSets(c Config, line func(string, ...any)) {
	ms := c.limited()
	for _, name := range []string{TriesMail, TriesConnections} {
		line("\tset %s {", name)
		line("\t\ttype ipv4_addr")
		line("\t\tsize 65535")
		line("\t\tflags dynamic")
		line("\t\tcounter")
		line("\t}")
	}
	values, _ := byLimit(ms, connections)
	for _, v := range values {
		line("\tset conns_%d {", v)
		line("\t\ttype ipv4_addr")
		line("\t\tsize 65535")
		line("\t\tflags dynamic")
		line("\t}")
	}
	values, _ = byLimit(ms, bandwidth)
	for _, v := range values {
		line("\tset rate_%d {", v)
		line("\t\ttype ipv4_addr")
		line("\t\tsize 65535")
		line("\t\tflags dynamic,timeout")
		line("\t\ttimeout 1m")
		line("\t}")
	}
}

// machineLimits writes the chain that holds each Machine to its egress limits (ADR 0105), on every
// packet from its tap before it is routed, so a connection to the host's egress gateway is held as
// one forwarded by the egress is: its packets to a mail port are dropped and counted; its new
// connection past the number it may hold open is dropped and counted; and its packets past its rate
// are dropped and counted, which holds a TCP flow to the rate and stops nothing.
func machineLimits(c Config, line func(string, ...any)) {
	ms := c.limited()
	line("\tchain machine_limits {")
	line("\t\ttype filter hook prerouting priority mangle; policy accept;")
	line("\t\tiifname \"%s*\" ip saddr @machines tcp dport { %s } add @%s { ip saddr } counter drop comment \"a Machine to a mail port\"", c.TapPrefix, mailPortList(), TriesMail)
	values, groups := byLimit(ms, connections)
	for _, v := range values {
		line("\t\tiifname \"%s*\" ip saddr { %s } ct state new add @conns_%d { ip saddr ct count over %d } add @%s { ip saddr } counter drop comment \"a Machine over its connections\"", c.TapPrefix, addrList(groups[v]), v, v, TriesConnections)
	}
	values, groups = byLimit(ms, bandwidth)
	for _, v := range values {
		rate := uint64(v) * 1_000_000 / 8
		line("\t\tiifname \"%s*\" ip saddr { %s } update @rate_%d { ip saddr limit rate over %d bytes/second burst %d bytes } counter drop comment \"a Machine over its bandwidth\"", c.TapPrefix, addrList(groups[v]), v, rate, rate/8)
	}
	line("\t}")
}

// Package network keeps the virtual networks of a host closed by default: it generates the nftables
// ruleset that confines each network to its own membership set, makes the WireGuard tunnel that
// carries the networks' prefixes between hosts, and applies both. The state it holds survives a
// restart of the host daemon.
package network

import (
	"net/netip"
	"sort"
	"time"
)

// Network is a virtual network: a membership set. Its prefix is the routed space, which no other
// network's prefix overlaps; its members are the prefix, the address of each microVM attached on
// this host, and the Remote members, which are those on other hosts.
type Network struct {
	Name   string       `json:"name"`
	Prefix netip.Prefix `json:"prefix"`
	// Endpoint is the address of the network's API endpoint, which the management plane reaches one
	// way. The zero value means the network has none.
	Endpoint netip.Addr `json:"endpoint"`
	// Remote are the addresses (/32) of the network's microVMs on other hosts.
	Remote []netip.Prefix `json:"remoteMembers"`
}

// Member is a microVM attached to a network: its own address, which mvmd chose and need not be
// inside the network's prefix.
type Member struct {
	Network string     `json:"network"`
	Address netip.Addr `json:"address"`
}

// Machine is a microVM of the host on no network: its address, and the egress limits its create
// asked for, zero where it asked for none.
type Machine struct {
	Address netip.Addr
	Limits  Limits
}

// Limits are what a Machine's egress is held to (ADR 0105): the rate its packets leave at, in Mbit/s,
// and the connections it holds open at once. Zero is no value: the host's own applies.
type Limits struct {
	BandwidthMbps uint32 `json:"bandwidthMbps,omitempty"`
	Connections   uint32 `json:"connections,omitempty"`
}

// The most a host's limits may be. A rate's rule meters bytes with a burst of an eighth of a second,
// and the kernel refuses a byte limit whose nanoseconds per second times its rate and burst passes 64
// bits, which is past 131,176 Mbit/s; MaxBandwidthMbps is that rounded down. A count of connections
// is a 32-bit number in its rule; MaxConnections is a round million, well inside it.
const (
	MaxBandwidthMbps = 100_000
	MaxConnections   = 1_000_000
)

// resolve fills each field of l that is zero from the host's limits, and holds each to the host's
// most where it sets one.
func (l Limits) resolve(def, most Limits) Limits {
	pick := func(asked, def, most uint32) uint32 {
		if asked == 0 {
			asked = def
		}
		if most != 0 && asked > most {
			asked = most
		}
		return asked
	}
	return Limits{BandwidthMbps: pick(l.BandwidthMbps, def.BandwidthMbps, most.BandwidthMbps), Connections: pick(l.Connections, def.Connections, most.Connections)}
}

// Peer is another host the tunnel reaches: its public key, where it listens, the prefixes it
// holds and its mesh address, which are the only addresses the tunnel accepts from it and sends to
// it. Mesh is the zero value for a peer that has none. Proxy is whether the peer runs mvm-proxy,
// whose mesh address alone of the hosts' reaches this host's microVMs.
type Peer struct {
	Name      string         `json:"name"`
	PublicKey string         `json:"publicKey"`
	Endpoint  netip.AddrPort `json:"endpoint"`
	Prefixes  []netip.Prefix `json:"prefixes"`
	Mesh      netip.Addr     `json:"meshAddress,omitzero"`
	Proxy     bool           `json:"proxy,omitempty"`
}

// allowed is what the tunnel accepts from p and routes to p: its prefixes and its mesh address.
func (p Peer) allowed() []netip.Prefix {
	out := append([]netip.Prefix(nil), p.Prefixes...)
	if p.Mesh.IsValid() {
		out = append(out, netip.PrefixFrom(p.Mesh, 32))
	}
	return out
}

// Config is everything the ruleset and the tunnel are made from.
type Config struct {
	Networks []Network
	Members  []Member
	// Machines are the host's microVMs that are no network's member, a Machine's as orch creates it
	// (naru ADR 0112 item 7): each passes the forged-source rule from its own address and leaves by
	// the egress, under its own policy and its egress limits, and reaches no network and no
	// management.
	Machines []Machine
	// Limits are the egress limits of a Machine whose create asked for none, --machine-bandwidth and
	// --machine-connections, and MaxLimits the most a create may ask for, --machine-bandwidth-max and
	// --machine-connections-max (ADR 0105). A field that is zero in both sets no limit of its kind.
	Limits, MaxLimits Limits
	Peers             []Peer
	// Mesh is the host's own address on the tunnel (naru ADR 0113 item 1); the zero value means none.
	Mesh netip.Addr
	// MeshPool is the prefix the hosts' mesh addresses come from (naru ADR 0119): of its sources, only a
	// proxy peer's reaches a microVM. The zero value drops the peers' own mesh addresses instead.
	MeshPool netip.Prefix
	// Management is the prefix of the management plane: nothing from a network reaches it, and it
	// reaches only a network's API endpoint.
	Management netip.Prefix
	// TapPrefix is the name prefix of the microVMs' tap devices, "mvmd" for mvmd's. A packet from one of
	// them whose source is no local member's is forged and is dropped and counted, and so is a new
	// connection from one to any address of the host. Empty turns both rules off.
	TapPrefix string
	// Egress is the interface a network's traffic leaves the cluster by. Empty means a network has
	// no egress.
	Egress string
	// Forbidden are the prefixes no Machine reaches, IPv4 and IPv6, --forbidden-prefix (ADR 0088):
	// a Machine's packet to one is dropped and counted before its egress is accepted, whatever its
	// own policy admits. Empty forbids nothing beyond the networks and the management prefix.
	Forbidden []netip.Prefix
	// Gateway is the address the host's egress gateway takes Machines' proxy connections on, at
	// wire.EgressPort (naru ADR 0081 item 1), and their model API requests on, at wire.LLMPort (ADR
	// 0111): a Machine reaches those ports of the host and no other, and nothing else reaches them. The zero value means the host runs no gateway.
	Gateway netip.Addr
	// GatewayUID is the ID of the gateway's user, wire.EgressUser, as the host gave it: with a
	// Gateway, the gateway reaches no mail port (ADR 0105, ADR 0151).
	GatewayUID uint32
	// LAN is the interface the host announces exposed addresses on; empty means the host exposes
	// none.
	LAN string
	// Exposures are the leases the host holds; the ruleset forwards their ports.
	Exposures []Exposure
	// Proxy is the host's mvm-proxy, which a proxy exposure's ports are redirected to; its zero
	// value means the host runs none, and refuses a proxy exposure.
	Proxy ProxyPorts
	// At is the time the leases' time left is counted from: the instant the ruleset is made.
	At time.Time
}

func sortedNetworks(in []Network) []Network {
	out := append([]Network(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func sortedPeers(in []Peer) []Peer {
	out := append([]Peer(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].PublicKey < out[j].PublicKey })
	return out
}

func sortedPrefixes(in []netip.Prefix) []netip.Prefix {
	out := append([]netip.Prefix(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

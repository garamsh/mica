package hostnet_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/garamsh/mica/daemon/internal/hostnet"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// The gateway's listeners in the lab, at the tap's gateway address.
const (
	gatewayHTTP  = 18080
	gatewayTLS   = 18443
	gatewayDNS   = 15353
	gatewayProxy = 13128
)

func withGateway(cfg hostnet.Config) hostnet.Config {
	cfg.Gateway = hostnet.Gateway{
		Address: cfg.IPv4Gateway, HTTPPort: gatewayHTTP, TLSPort: gatewayTLS, DNSPort: gatewayDNS, Ports: []uint16{gatewayProxy},
	}
	return cfg
}

// open lets the guest send TCP, UDP and ICMP anywhere outside, so what the
// gateway takes or drops is not the policy's doing.
func open() machine.NetworkPolicy {
	return machine.NetworkPolicy{Egress: []machine.NetworkRule{
		allow("192.0.2.0/24", machine.ProtocolAny),
		allow("198.51.100.0/24", machine.ProtocolAny),
		allow("2001:db8:1::/64", machine.ProtocolAny),
	}}
}

// listenTCP stands in for one of the gateway's TCP listeners.
func listenTCP(t *testing.T, port int) {
	t.Helper()
	ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
}

// answered sends a SYN from the guest to dst:dport and reports whether a
// SYN-ACK comes back to the guest from that address and port.
func (g *guest) answered(dst netip.Addr, sport, dport uint16) bool {
	g.port.drain()
	g.port.send(syn4(g.hostMAC, g.mac, g.ip4, dst, sport, dport))
	return g.port.receives(func(s seen) bool {
		const synAck = 0x12
		return s.proto == 6 && s.src == dst && s.sport == dport && s.dport == sport && s.flags == synAck
	})
}

// leaves reports whether the guest's frame comes out of the uplink as a
// packet to dst of the protocol on dport (any port when it is zero). A TCP SYN
// to the control port, which the gateway leaves to the policy, follows it.
func (g *guest) leaves(t *testing.T, frame []byte, dst netip.Addr, proto byte, dport uint16) bool {
	t.Helper()
	ctl := syn4(g.hostMAC, g.mac, g.ip4, outside4, 40999, control)
	return outcome(t, g.port, g.l.outside, frame, ctl,
		func(s seen) bool { return s.dst == dst && s.proto == proto && (dport == 0 || s.dport == dport) },
		func(s seen) bool { return s.proto == 6 && s.dst == outside4 && s.dport == control })
}

// echo4 is an Ethernet frame holding an ICMP echo request.
func echo4(dst, src net.HardwareAddr, from, to netip.Addr) []byte {
	m := []byte{8, 0, 0, 0, 0, 1, 0, 1}
	binary.BigEndian.PutUint16(m[2:], checksum(m))
	return ethernet(dst, src, 0x0800, ipv4Packet(from, to, 1, m))
}

// ADR 0118 item 7: a Machine's TCP 80 and 443 go to the gateway's listeners
// whatever address they were sent to, and are answered from that address.
// Its policy would let both leave, so the gateway is what keeps them in; a
// port the gateway does not take still leaves by the policy.
func TestGateway_SendsAMachinesTCP80And443ToTheGatewaysListeners(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withGateway(ipv4Only()))
		g := l.start("m", open())
		listenTCP(t, gatewayHTTP)
		listenTCP(t, gatewayTLS)

		assert.True(t, g.answered(outside4, 40001, 80), "port 80 is answered by the gateway's HTTP listener")
		assert.True(t, g.answered(other4, 40002, 443), "port 443 is answered by the gateway's TLS listener")
		assert.False(t, g.leaves(t, syn4(g.hostMAC, g.mac, g.ip4, outside4, 40003, 443), outside4, 6, 443), "port 443 does not leave the node")
		assert.True(t, g.leaves(t, syn4(g.hostMAC, g.mac, g.ip4, outside4, 40004, 22), outside4, 6, 22), "control: a port the gateway does not take leaves by the policy")
	})
}

// The guest reaches the gateway's other ports at its address, as a program
// that uses its proxy does, and no other port of the node: the policy does
// not name the node, so only the gateway's chain admits these.
func TestGateway_AdmitsTheGatewaysOwnPortsAtItsAddress(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withGateway(ipv4Only()))
		g := l.start("m", open())
		listenTCP(t, gatewayProxy)
		listenTCP(t, gatewayProxy+1)
		gw := l.cfg.IPv4Gateway

		assert.True(t, g.answered(gw, 40001, gatewayProxy), "the proxy port is reached")
		assert.False(t, g.answered(gw, 40002, gatewayProxy+1), "another port of the node is not")
	})
}

// A Machine's port 53, UDP and TCP, goes to the gateway's DNS listener,
// whichever resolver it asked.
func TestGateway_SendsAMachinesDNSToTheGatewaysListener(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withGateway(ipv4Only()))
		g := l.start("m", open())
		dns, err := net.ListenUDP("udp4", &net.UDPAddr{Port: gatewayDNS})
		require.NoError(t, err)
		t.Cleanup(func() { _ = dns.Close() })
		listenTCP(t, gatewayDNS)

		for _, resolver := range []netip.Addr{l.cfg.Resolvers[0], outside4} {
			g.port.send(udp4(g.hostMAC, g.mac, g.ip4, resolver, 40000, 53))
			require.NoError(t, dns.SetReadDeadline(time.Now().Add(2*time.Second)))
			buf := make([]byte, 64)
			n, from, err := dns.ReadFromUDPAddrPort(buf)
			require.NoError(t, err, "a query to %s reaches the gateway's DNS listener", resolver)
			assert.Equal(t, "mcad", string(buf[:n]))
			assert.Equal(t, g.ip4, from.Addr(), "the query keeps the guest's address, which the gateway knows it by")
		}
		assert.True(t, g.answered(outside4, 40001, 53), "TCP 53 is answered by the gateway's DNS listener")
		assert.False(t, g.leaves(t, udp4(g.hostMAC, g.mac, g.ip4, outside4, 40002, 53), outside4, 17, 53), "a query does not leave the node")
	})
}

// The rest of a Machine's UDP, QUIC's included, its ICMP and its IPv6 are
// dropped though its policy allows them. The control is the same Machine on
// the same node before the gateway is configured, where each of them leaves;
// the node then restarts with the gateway, as an operator turns it on.
func TestGateway_DropsAMachinesOtherUDPAndICMPAndIPv6(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", open())
		frames := []struct {
			name  string
			frame []byte
			dst   netip.Addr
			proto byte
			dport uint16
		}{
			{"UDP 443, QUIC", udp4(g.hostMAC, g.mac, g.ip4, outside4, 40000, 443), outside4, 17, 443},
			{"UDP to another port", udp4(g.hostMAC, g.mac, g.ip4, other4, 40000, 5000), other4, 17, 5000},
			{"an ICMP echo", echo4(g.hostMAC, g.mac, g.ip4, outside4), outside4, 1, 0},
			{"IPv6 UDP", udp6(g.hostMAC, g.mac, g.ip6, outside6, 40000, 5000), outside6, 17, 5000},
			{"IPv6 TCP", syn6(g.hostMAC, g.mac, g.ip6, outside6, 40000, 5000), outside6, 6, 0},
		}
		for _, f := range frames {
			require.True(t, g.leaves(t, f.frame, f.dst, f.proto, f.dport), "control: without the gateway, %s leaves by the policy", f.name)
		}

		n, err := hostnet.New(withGateway(dualStack()))
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = n.Reconcile(context.Background(), nil) })
		lost, err := n.Reconcile(context.Background(), []machine.Machine{record(g, machine.StateRunning, open())})
		require.NoError(t, err)
		require.Empty(t, lost)

		for _, f := range frames {
			assert.False(t, g.leaves(t, f.frame, f.dst, f.proto, f.dport), "with the gateway, %s is dropped", f.name)
		}
	})
}

const gatewayTCP = 19000

func withTCPGateway(cfg hostnet.Config) hostnet.Config {
	cfg = withGateway(cfg)
	cfg.Gateway.TCPPort = gatewayTCP
	return cfg
}

// tcp4 is syn4 with other TCP flags.
func tcp4(dst, src net.HardwareAddr, from, to netip.Addr, sport, dport uint16, flags byte) []byte {
	s := make([]byte, 20)
	binary.BigEndian.PutUint16(s, sport)
	binary.BigEndian.PutUint16(s[2:], dport)
	binary.BigEndian.PutUint32(s[4:], 1)
	s[12], s[13] = 5<<4, flags
	binary.BigEndian.PutUint16(s[14:], 65535)
	binary.BigEndian.PutUint16(s[16:], pseudoChecksum(from, to, 6, s))
	return ethernet(dst, src, 0x0800, ipv4Packet(from, to, 6, s))
}

// reachesOutside reports whether the guest's frame comes out of the uplink as a packet to dst of
// the protocol. With the gateway's TCP port set nothing of a Machine's leaves, so there is no
// control frame to wait for: the caller shows the frame leaving without the gateway, or answered.
func (g *guest) reachesOutside(frame []byte, dst netip.Addr, proto byte) bool {
	g.l.outside.drain()
	g.port.send(frame)
	return g.l.outside.receives(func(s seen) bool { return s.dst == dst && s.proto == proto })
}

// ADR 0231: with the gateway's TCP port set, a Machine's TCP to any other port goes to that
// listener and is answered from the address it was sent to, though its policy would let it leave.
// Port 25 goes nowhere, and the gateway's own address is left as it is.
func TestGateway_SendsTheRestOfAMachinesTCPButPort25ToTheTCPListener(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withTCPGateway(ipv4Only()))
		g := l.start("m", open())
		for _, port := range []int{gatewayTCP, gatewayProxy, gatewayProxy + 1} {
			listenTCP(t, port)
		}
		gw := l.cfg.IPv4Gateway

		assert.True(t, g.answered(outside4, 40001, 22), "port 22 is answered by the gateway's TCP listener")
		assert.True(t, g.answered(other4, 40002, 8080), "and so is any other port")
		assert.False(t, g.reachesOutside(syn4(g.hostMAC, g.mac, g.ip4, outside4, 40003, 22), outside4, 6), "port 22 does not leave the node")
		assert.False(t, g.answered(outside4, 40004, 25), "port 25 is not answered")
		assert.False(t, g.reachesOutside(syn4(g.hostMAC, g.mac, g.ip4, outside4, 40005, 25), outside4, 6), "nor does it leave")
		assert.True(t, g.answered(gw, 40006, gatewayProxy), "the proxy is reached at its own port")
		assert.False(t, g.answered(gw, 40007, gatewayProxy+1), "another port of the gateway's address is not sent to the listener")
	})
}

// A TCP packet connection tracking finds invalid is not translated, so nothing but the drop of
// it keeps it from leaving by a policy that allows its destination. The control is the SYN of
// the same ports, which the listener answers.
func TestGateway_DropsAMachinesInvalidTCP(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withTCPGateway(ipv4Only()))
		g := l.start("m", open())
		listenTCP(t, gatewayTCP)
		require.True(t, g.answered(outside4, 40001, 22), "control")

		const synFin = 0x03
		assert.False(t, g.reachesOutside(tcp4(g.hostMAC, g.mac, g.ip4, outside4, 40002, 22, synFin), outside4, 6))
	})
}

// A protocol that is neither TCP, UDP nor ICMP has no way through the gateway, so it is dropped
// though the policy allows it. The control is the same Machine before the gateway is configured.
func TestGateway_DropsAMachinesOtherProtocols(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		g := l.start("m", open())
		frames := map[string]struct {
			proto byte
			body  []byte
		}{
			"the experimental 253": {253, []byte{0, 0, 0, 0}},
			"ESP":                  {50, []byte{0, 0, 1, 0, 0, 0, 0, 1}},
		}
		frame := func(proto byte, body []byte) []byte {
			return ethernet(g.hostMAC, g.mac, 0x0800, ipv4Packet(g.ip4, outside4, proto, body))
		}
		for name, f := range frames {
			require.True(t, g.reachesOutside(frame(f.proto, f.body), outside4, f.proto), "control: without the gateway, %s leaves", name)
		}

		n, err := hostnet.New(withTCPGateway(ipv4Only()))
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = n.Reconcile(context.Background(), nil) })
		lost, err := n.Reconcile(context.Background(), []machine.Machine{record(g, machine.StateRunning, open())})
		require.NoError(t, err)
		require.Empty(t, lost)

		for name, f := range frames {
			assert.False(t, g.reachesOutside(frame(f.proto, f.body), outside4, f.proto), "with the gateway, %s is dropped", name)
		}
	})
}

// The answers of a connection made to a Machine are not sent to the gateway: only a connection
// the Machine opens is translated.
func TestGateway_LeavesTheAnswersOfAConnectionMadeToAMachine(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withTCPGateway(ipv4Only()))
		policy := open()
		policy.Ingress = []machine.NetworkRule{allow("192.0.2.0/24", machine.ProtocolAny)}
		g := l.start("m", policy)

		g.port.drain()
		l.outside.send(tcp4(l.upMAC, l.outsideMAC, outside4, g.ip4, 40100, 8080, 0x02))
		require.True(t, g.port.receives(func(s seen) bool { return s.proto == 6 && s.dport == 8080 }), "control: the SYN reaches the Machine")

		l.outside.drain()
		g.port.send(tcp4(g.hostMAC, g.mac, g.ip4, outside4, 8080, 40100, 0x12))
		assert.True(t, l.outside.receives(func(s seen) bool { return s.dst == outside4 && s.sport == 8080 && s.dport == 40100 }), "the SYN-ACK leaves for the caller")
	})
}

// wide lets the guest send to every IPv4 address, the node's own among them.
func wide() machine.NetworkPolicy {
	return machine.NetworkPolicy{Egress: []machine.NetworkRule{allow("0.0.0.0/0", machine.ProtocolAny)}}
}

// A port of the gateway's address that is not one of the gateway's is not sent to the listener,
// and no policy opens it: it is a port of the node's own. The control is the proxy port.
func TestGateway_ClosesTheOtherPortsOfTheGatewaysAddressToAPolicyThatAllowsThem(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withTCPGateway(ipv4Only()))
		g := l.start("m", wide())
		listenTCP(t, gatewayProxy)
		listenTCP(t, gatewayProxy+1)
		gw := l.cfg.IPv4Gateway

		require.True(t, g.answered(gw, 40001, gatewayProxy), "control")
		assert.False(t, g.answered(gw, 40002, gatewayProxy+1))
	})
}

// A connection a Machine made by its policy before the listener was set is not carried on
// directly once it is.
func TestGateway_DropsAConnectionMadeBeforeTheTCPListenerWasSet(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withGateway(ipv4Only()))
		g := l.start("m", wide())
		l.outside.drain()
		g.port.send(syn4(g.hostMAC, g.mac, g.ip4, outside4, 40001, 22))
		var sport uint16
		require.True(t, l.outside.receives(func(s seen) bool { sport = s.sport; return s.proto == 6 && s.dport == 22 }))
		g.port.drain()
		l.outside.send(tcp4(l.upMAC, l.outsideMAC, outside4, hostUp4, 22, sport, 0x12))
		require.True(t, g.port.receives(func(s seen) bool { return s.proto == 6 && s.sport == 22 }), "control: the connection is made")
		const ack = 0x10
		require.True(t, g.reachesOutside(tcp4(g.hostMAC, g.mac, g.ip4, outside4, 40001, 22, ack), outside4, 6), "control: and carried on")

		n, err := hostnet.New(withTCPGateway(ipv4Only()))
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = n.Reconcile(context.Background(), nil) })
		lost, err := n.Reconcile(context.Background(), []machine.Machine{record(g, machine.StateRunning, wide())})
		require.NoError(t, err)
		require.Empty(t, lost)

		assert.False(t, g.reachesOutside(tcp4(g.hostMAC, g.mac, g.ip4, outside4, 40001, 22, ack), outside4, 6))
	})
}

// A table that keeps a packet out of connection tracking, as some network plugins' do, leaves it
// untranslated: it does not leave by the policy for that. The control is the same SYN before the
// table, which the listener answers.
func TestGateway_DropsAMachinesUntrackedTCP(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, withTCPGateway(ipv4Only()))
		g := l.start("m", wide())
		listenTCP(t, gatewayTCP)
		require.True(t, g.answered(outside4, 40001, 22), "control")

		notrackEverything(t)

		assert.False(t, g.reachesOutside(syn4(g.hostMAC, g.mac, g.ip4, outside4, 40002, 22), outside4, 6))
	})
}

// notrackEverything adds a table that keeps every packet out of connection tracking.
func notrackEverything(t *testing.T) {
	t.Helper()
	c, err := nftables.New()
	require.NoError(t, err)
	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: "raw"})
	chain := c.AddChain(&nftables.Chain{
		Table: table, Name: "pre", Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRaw,
	})
	c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{&expr.Notrack{}}})
	require.NoError(t, c.Flush())
}

// loopbackHolds is every address of the loopback link but the kernel's own.
func loopbackHolds(t *testing.T) []string {
	t.Helper()
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	addrs, err := netlink.AddrList(lo, netlink.FAMILY_V4)
	require.NoError(t, err)
	var held []string
	for _, a := range addrs {
		if !a.IP.IsLoopback() {
			held = append(held, a.IPNet.String())
		}
	}
	return held
}

// A gateway's address that nothing on the node holds becomes one of the node's when the daemon
// starts, so a listener bound to it answers a Machine, whichever handler's prefix it is of.
func TestGateway_IsAnsweredAtAnAddressNothingElseOnTheNodeHolds(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		lo, err := netlink.LinkByName("lo")
		require.NoError(t, err)
		require.NoError(t, netlink.LinkSetUp(lo))
		cfg := withTCPGateway(ipv4Only())
		cfg.Gateway.Address = netip.MustParseAddr("10.77.255.1")
		at := func(port int) string { return fmt.Sprintf("%s:%d", cfg.Gateway.Address, port) }
		_, err = net.Listen("tcp4", at(gatewayTCP))
		require.Error(t, err, "control: the node does not hold the address yet")

		l := newLab(t, cfg)
		_, err = l.net.Reconcile(context.Background(), nil)
		require.NoError(t, err)
		g := l.start("m", machine.NetworkPolicy{})
		for _, port := range []int{gatewayTCP, gatewayProxy, gatewayTLS} {
			ln, err := net.Listen("tcp4", at(port))
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
		}

		assert.True(t, g.answered(outside4, 40001, 443), "port 443 is answered by the TLS listener")
		assert.True(t, g.answered(outside4, 40002, 22), "port 22 is answered by the TCP listener")
		assert.True(t, g.answered(cfg.Gateway.Address, 40003, gatewayProxy), "the proxy is reached at its own address")
	})
}

// The address is micad's to put on the loopback link and to take off it: a start with another
// address, or none, leaves the earlier one nowhere, and an address the node's own interface holds is
// not put there at all.
func TestReconcile_HoldsTheGatewaysAddressOfTheConfigurationAndNoEarlierOne(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		for _, c := range []struct {
			name, address string
			want          []string
		}{
			{"an address of nobody", "10.77.255.1", []string{"10.77.255.1/32"}},
			{"the same again", "10.77.255.1", []string{"10.77.255.1/32"}},
			{"another", "10.77.255.2", []string{"10.77.255.2/32"}},
			{"the address of the taps, of which there may be none", "10.77.0.1", []string{"10.77.0.1/32"}},
			{"the node's own", hostUp4.String(), nil},
			{"one of nobody once more", "10.77.255.1", []string{"10.77.255.1/32"}},
			{"none", "", nil},
		} {
			l.cfg = ipv4Only()
			if c.address != "" {
				l.cfg = withGateway(l.cfg)
				l.cfg.Gateway.Address = netip.MustParseAddr(c.address)
			}
			_, err := restarted(t, l).Reconcile(context.Background(), nil)
			require.NoError(t, err, c.name)
			assert.Equal(t, c.want, loopbackHolds(t), c.name)
		}
	})
}

// A Machine's tap goes with the Machine, so the address it shares with the gateway is held beside it.
func TestReconcile_HoldsTheGatewaysAddressBesideATapThatHoldsItToo(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		policy := open()
		g := l.start("m", policy)
		l.cfg = withGateway(l.cfg)
		_, err := restarted(t, l).Reconcile(context.Background(), []machine.Machine{record(g, machine.StateRunning, policy)})
		require.NoError(t, err)

		assert.Equal(t, []string{l.cfg.IPv4Gateway.String() + "/32"}, loopbackHolds(t))
	})
}

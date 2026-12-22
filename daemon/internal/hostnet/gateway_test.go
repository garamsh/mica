package hostnet_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		return s.proto == 6 && s.src == dst && s.sport == dport && s.dport == sport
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

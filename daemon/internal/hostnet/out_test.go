package hostnet_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/hostnet"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// leaves reports whether the guest's frame comes out of the uplink as a packet to dst of the
// protocol. The frame must pass the tap, so that what stops it is behind the tap.
func (g *guest) leaves(t *testing.T, frame []byte, dst netip.Addr, proto byte) bool {
	t.Helper()
	g.l.outside.drain()
	require.True(t, g.passesTap(t, frame), "the setup: the frame passes the tap")
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		f, ok := g.l.outside.next(time.Until(deadline))
		if !ok {
			return false
		}
		if s, ok := parse(f); ok && s.dst == dst && s.proto == proto && s.dport != control {
			return true
		}
	}
}

// Nothing a Machine opens leaves the node by the node's own routing, with an egress gateway or
// without one, whatever the protocol (ADR 0262). The policy admits every connection to the
// Machine, which opens none of its own. The control is the same frame once micad's tables are
// gone: then the node routes each of them out.
func TestOut_NothingAMachineOpensLeavesTheNode(t *testing.T) {
	everything := machine.NetworkPolicy{Ingress: []machine.NetworkRule{
		allow("0.0.0.0/0", machine.ProtocolAny), allow("::/0", machine.ProtocolAny),
	}}
	for _, node := range []struct {
		name string
		cfg  func(hostnet.Config) hostnet.Config
	}{
		{"without a gateway", func(c hostnet.Config) hostnet.Config { return c }},
		{"with one", withGateway},
	} {
		t.Run(node.name+", IPv4", func(t *testing.T) {
			inNamespace(t, func(t *testing.T) {
				l := newLab(t, node.cfg(ipv4Only()))
				g := l.start("m", everything)
				const synFin = 0x03
				frames := []struct {
					name  string
					frame []byte
					proto byte
				}{
					{"TCP 80", syn4(g.hostMAC, g.mac, g.ip4, outside4, 41001, 80), 6},
					{"TCP 443", syn4(g.hostMAC, g.mac, g.ip4, outside4, 41002, 443), 6},
					{"TCP 22", syn4(g.hostMAC, g.mac, g.ip4, outside4, 41003, 22), 6},
					{"TCP 25", syn4(g.hostMAC, g.mac, g.ip4, outside4, 41004, 25), 6},
					{"TCP that connection tracking finds invalid", tcp4(g.hostMAC, g.mac, g.ip4, outside4, 41005, 22, synFin), 6},
					{"UDP 53", udp4(g.hostMAC, g.mac, g.ip4, outside4, 41006, 53), 17},
					{"UDP 443, QUIC", udp4(g.hostMAC, g.mac, g.ip4, outside4, 41007, 443), 17},
					{"UDP to another port", udp4(g.hostMAC, g.mac, g.ip4, outside4, 41008, 5000), 17},
					{"an ICMP echo", echo4(g.hostMAC, g.mac, g.ip4, outside4), 1},
					{"ESP", ethernet(g.hostMAC, g.mac, 0x0800, ipv4Packet(g.ip4, outside4, 50, []byte{0, 0, 1, 0, 0, 0, 0, 1})), 50},
				}
				for _, f := range frames {
					assert.False(t, g.leaves(t, f.frame, outside4, f.proto), f.name)
				}
				dropTables(t)
				for _, f := range frames {
					assert.True(t, g.leaves(t, f.frame, outside4, f.proto), "control: %s, with micad's tables gone", f.name)
				}
			})
		})
		t.Run(node.name+", IPv6", func(t *testing.T) {
			inNamespace(t, func(t *testing.T) {
				l := newLab(t, node.cfg(dualStack()))
				g := l.start("m", everything)
				frames := []struct {
					name  string
					frame []byte
					proto byte
				}{
					{"TCP 443", syn6(g.hostMAC, g.mac, g.ip6, outside6, 41001, 443), 6},
					{"UDP", udp6(g.hostMAC, g.mac, g.ip6, outside6, 41002, 5000), 17},
				}
				for _, f := range frames {
					assert.False(t, g.leaves(t, f.frame, outside6, f.proto), f.name)
				}
				dropTables(t)
				for _, f := range frames {
					assert.True(t, g.leaves(t, f.frame, outside6, f.proto), "control: %s, with micad's tables gone", f.name)
				}
			})
		})
	}
}

// A Machine reaches no other Machine of the node, whose policy admits it, and no port of the node.
// The controls are the host's own datagram, which the same policy admits, and the Machine's once
// micad's tables are gone.
func TestOut_AMachineReachesNoOtherMachineAndNoPortOfTheNode(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		to := l.start("to", machine.NetworkPolicy{Ingress: []machine.NetworkRule{allow("0.0.0.0/0", machine.ProtocolUDP, 8080, control)}})
		from := l.start("from", machine.NetworkPolicy{})
		require.True(t, to.admits(t, outside4, 8080), "the setup: the policy admits the port")

		arrives := func() bool {
			to.port.drain()
			require.True(t, from.passesTap(t, from.to4(to.ip4, 8080)), "the setup: the datagram passes the tap")
			return to.port.receives(func(s seen) bool { return s.proto == 17 && s.src == from.ip4 && s.dport == 8080 })
		}
		node, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 5000})
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })
		heard := func() bool {
			require.True(t, from.passesTap(t, from.to4(l.cfg.IPv4Gateway, 5000)), "the setup: the datagram passes the tap")
			require.NoError(t, node.SetReadDeadline(time.Now().Add(500*time.Millisecond)))
			_, _, err := node.ReadFromUDPAddrPort(make([]byte, 64))
			return err == nil
		}

		assert.False(t, arrives(), "the other Machine")
		assert.False(t, heard(), "a port of the node")

		dropTables(t)
		assert.True(t, arrives(), "control: with micad's tables gone, the other Machine is reached")
		assert.True(t, heard(), "control: and the node")
	})
}

// A connection a Machine opened while an earlier release's rules let it is not carried on once this
// release's are in place, though connection tracking calls it established.
func TestOut_AConnectionOpenedUnderAnEarlierReleaseIsNotCarriedOn(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		g := l.start("m", machine.NetworkPolicy{})
		// The earlier release's tables, as far as this test needs them: they track connections
		// and let the Machine's pass.
		dropTables(t)
		c, err := nftables.New()
		require.NoError(t, err)
		table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "mcad"})
		chain := c.AddChain(&nftables.Chain{Table: table, Name: "forward", Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter})
		c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
			&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
			&expr.Verdict{Kind: expr.VerdictAccept},
		}})
		require.NoError(t, c.Flush())

		const synAck, ack = 0x12, 0x10
		require.True(t, g.leaves(t, syn4(g.hostMAC, g.mac, g.ip4, outside4, 40001, 22), outside4, 6), "the setup: the connection is opened")
		g.port.drain()
		l.outside.send(tcp4(l.upMAC, l.outsideMAC, outside4, g.ip4, 22, 40001, synAck))
		require.True(t, g.port.receives(func(s seen) bool { return s.proto == 6 && s.sport == 22 }), "the setup: and answered")
		carryOn := tcp4(g.hostMAC, g.mac, g.ip4, outside4, 40001, 22, ack)
		require.True(t, g.leaves(t, carryOn, outside4, 6), "control: and carried on")

		lost, err := restarted(t, l).Reconcile(context.Background(), []machine.Machine{record(g, machine.StateRunning, machine.NetworkPolicy{})})
		require.NoError(t, err)
		require.Empty(t, lost)

		assert.False(t, g.leaves(t, carryOn, outside4, 6))
	})
}

package hostnet_test

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// outcome sends frame and then control from sender, and reports whether
// observer saw a frame matching target before it saw the control. The control
// takes the same path as the frame, so once it has arrived a frame that has not
// was dropped; if it never arrives the test fails, since nothing is shown.
func outcome(t *testing.T, sender, observer *port, frame, control []byte, target, isControl func(seen) bool) bool {
	t.Helper()
	observer.drain()
	sender.send(frame)
	sender.send(control)
	got := false
	deadline := time.Now().Add(3 * time.Second)
	for {
		f, ok := observer.next(time.Until(deadline))
		require.True(t, ok, "the control frame never arrived, so the outcome shows nothing")
		s, ok := parse(f)
		if !ok {
			continue
		}
		if isControl(s) {
			return got
		}
		if target(s) {
			got = true
		}
	}
}

func udpTo(dst netip.Addr, dport uint16) func(seen) bool {
	return func(s seen) bool { return s.proto == 17 && s.dst == dst && s.dport == dport }
}

const control = 9999

// ingressOn lets the first outside send the guest UDP on the ports, and on the
// control port.
func ingressOn(ports ...uint16) machine.NetworkPolicy {
	ports = append(ports, control)
	return machine.NetworkPolicy{Ingress: []machine.NetworkRule{
		allow("192.0.2.0/24", machine.ProtocolUDP, ports...),
		allow("2001:db8:1::/64", machine.ProtocolUDP, ports...),
	}}
}

func (g *guest) to4(dst netip.Addr, dport uint16) []byte {
	return udp4(g.hostMAC, g.mac, g.ip4, dst, 40000, dport)
}

func (g *guest) to6(dst netip.Addr, dport uint16) []byte {
	return udp6(g.hostMAC, g.mac, g.ip6, dst, 40000, dport)
}

// admits reports whether a datagram from the outside address reaches the guest
// on the port, with one to the control port, which the policy must admit, sent
// after it.
func (g *guest) admits(t *testing.T, from netip.Addr, dport uint16) bool {
	t.Helper()
	to, datagram := g.ip4, func(port uint16) []byte { return udp4(g.l.upMAC, g.l.outsideMAC, from, g.ip4, 40000, port) }
	if from.Is6() {
		to, datagram = g.ip6, func(port uint16) []byte { return udp6(g.l.upMAC, g.l.outsideMAC, from, g.ip6, 40000, port) }
	}
	return outcome(t, g.l.outside, g.port, datagram(dport), datagram(control), udpTo(to, dport), func(s seen) bool { return s.dport == control && s.proto == 17 })
}

// passesTap sends the guest's frame and reports whether it passed the check at
// its tap: whether the node took it in, whatever became of it then. A table of
// the test's own counts what comes in by the tap, before any other rule. A
// datagram from the guest's own address, which the tap passes, follows the
// frame, so once it is counted the frame is too or was dropped.
func (g *guest) passesTap(t *testing.T, frame []byte) bool {
	t.Helper()
	c, err := nftables.New()
	require.NoError(t, err)
	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "probe"})
	chain := c.AddChain(&nftables.Chain{
		Table: table, Name: "seen", Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRaw,
	})
	name := make([]byte, 16)
	copy(name, g.tap)
	fromTap := []expr.Any{&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: name}}
	c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: append(slices.Clone(fromTap),
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binary.BigEndian.AppendUint16(nil, control)},
		&expr.Counter{}, &expr.Verdict{Kind: expr.VerdictAccept})})
	c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: append(slices.Clone(fromTap), &expr.Counter{})})
	require.NoError(t, c.Flush())
	defer func() {
		c.DelTable(table)
		require.NoError(t, c.Flush())
	}()
	counted := func() (controls, others uint64) {
		rules, err := c.GetRules(table, chain)
		require.NoError(t, err)
		require.Len(t, rules, 2)
		var n [2]uint64
		for i, r := range rules {
			for _, e := range r.Exprs {
				if counter, ok := e.(*expr.Counter); ok {
					n[i] = counter.Packets
				}
			}
		}
		return n[0], n[1]
	}

	g.port.send(frame)
	if g.ip4.IsValid() {
		g.port.send(g.to4(outside4, control))
	} else {
		g.port.send(g.to6(outside6, control))
	}
	var passed bool
	require.True(t, eventually(func() bool {
		controls, others := counted()
		passed = others > 0
		return controls > 0
	}), "the control frame never passed the tap, so the outcome shows nothing")
	return passed
}

func TestTap_DropsAFrameThatIsNotTheMachinesOwn(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", machine.NetworkPolicy{})
		otherMAC := net.HardwareAddr{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
		peer := l.start("n", machine.NetworkPolicy{})

		t.Run("IPv4", func(t *testing.T) {
			assert.True(t, g.passesTap(t, g.to4(outside4, 5000)), "control: its own frame passes")
			spoofed := netip.MustParseAddr("10.77.0.99")
			assert.False(t, g.passesTap(t, udp4(g.hostMAC, g.mac, spoofed, outside4, 40000, 5000)), "another source address")
			assert.False(t, g.passesTap(t, udp4(g.hostMAC, g.mac, peer.ip4, outside4, 40000, 5000)), "another Machine's address, which a host's firewall that admits Machines by their address would take for that Machine's")
			assert.False(t, g.passesTap(t, udp4(g.hostMAC, otherMAC, g.ip4, outside4, 40000, 5000)), "another MAC")
		})
		t.Run("IPv6", func(t *testing.T) {
			assert.True(t, g.passesTap(t, g.to6(outside6, 5000)), "control: its own frame passes")
			spoofed := netip.MustParseAddr("fd77::dead")
			assert.False(t, g.passesTap(t, udp6(g.hostMAC, g.mac, spoofed, outside6, 40000, 5000)), "another source address")
			assert.False(t, g.passesTap(t, udp6(g.hostMAC, otherMAC, g.ip6, outside6, 40000, 5000)), "another MAC")
		})
		t.Run("ARP", func(t *testing.T) {
			// The host answers any request for its gateway address, so an
			// answer addressed to a sender shows its request passed the tap.
			ask := func(ether, sha net.HardwareAddr, spa string) []byte {
				return arpFrame(net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, ether, 1, sha, netip.MustParseAddr(spa), make(net.HardwareAddr, 6), netip.MustParseAddr("10.77.0.1"))
			}
			answered := map[netip.Addr]bool{}
			g.port.drain()
			g.port.send(ask(g.mac, g.mac, "10.77.0.77"))    // another sender address
			g.port.send(ask(g.mac, otherMAC, "10.77.0.78")) // another sender MAC in the message
			g.port.send(ask(g.mac, g.mac, g.ip4.String()))  // its own
			require.True(t, g.port.receives(func(s seen) bool {
				if s.arpOp == 2 {
					answered[s.dst] = true
				}
				return answered[g.ip4]
			}), "control: the host answers the Machine's own request")
			for _, a := range []string{"10.77.0.77", "10.77.0.78"} {
				assert.False(t, answered[netip.MustParseAddr(a)], "a request with %s is not answered", a)
			}
		})
	})
}

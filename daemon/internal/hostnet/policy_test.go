package hostnet_test

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

func TestPolicy_EgressPassesWhatARuleAllowsAndDropsTheRest(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", egressTo(5000))
		wide := l.start("wide", machine.NetworkPolicy{Egress: []machine.NetworkRule{
			allow("198.51.100.0/24", machine.ProtocolUDP, 5000, control),
			allow("2001:db8:2::/64", machine.ProtocolUDP, 5000, control),
		}})
		wide.ctl4, wide.ctl6 = other4, other6

		t.Run("IPv4", func(t *testing.T) {
			assert.True(t, g.reaches(t, g.to4(outside4, 5000), outside4, 5000), "control: an allowed destination and port")
			assert.False(t, g.reaches(t, g.to4(outside4, 5001), outside4, 5001), "a port no rule names")
			assert.False(t, g.reaches(t, g.to4(other4, 5000), other4, 5000), "a destination no rule names")
			assert.True(t, wide.reaches(t, wide.to4(other4, 5000), other4, 5000), "control: that destination is routable, and a rule that names it passes it")
		})
		t.Run("IPv6", func(t *testing.T) {
			assert.True(t, g.reaches(t, g.to6(outside6, 5000), outside6, 5000), "control: an allowed destination and port")
			assert.False(t, g.reaches(t, g.to6(outside6, 5001), outside6, 5001), "a port no rule names")
			assert.False(t, g.reaches(t, g.to6(other6, 5000), other6, 5000), "a destination no rule names")
			assert.True(t, wide.reaches(t, wide.to6(other6, 5000), other6, 5000), "control: that destination is routable, and a rule that names it passes it")
		})
		t.Run("what leaves the node is masqueraded", func(t *testing.T) {
			sourceOf := func(dst netip.Addr, frame []byte) netip.Addr {
				l.outside.drain()
				g.port.send(frame)
				var got netip.Addr
				require.True(t, l.outside.receives(func(s seen) bool {
					if s.proto == 17 && s.dst == dst && s.dport == 5000 {
						got = s.src
						return true
					}
					return false
				}))
				return got
			}
			assert.Equal(t, hostUp4, sourceOf(outside4, g.to4(outside4, 5000)))
			assert.Equal(t, hostUp6, sourceOf(outside6, g.to6(outside6, 5000)))
		})
	})
}

func TestPolicy_ADestinationInsideANoMasqueradePrefixKeepsTheMachinesSource(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		cfg := dualStack()
		cfg.NoMasquerade = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8:1::/64")}
		l := newLab(t, cfg)
		g := l.start("m", machine.NetworkPolicy{Egress: []machine.NetworkRule{
			allow("192.0.2.0/24", machine.ProtocolUDP, 5000),
			allow("198.51.100.0/24", machine.ProtocolUDP, 5000),
			allow("2001:db8:1::/64", machine.ProtocolUDP, 5000),
			allow("2001:db8:2::/64", machine.ProtocolUDP, 5000),
		}})
		sourceOf := func(dst netip.Addr, frame []byte) netip.Addr {
			l.outside.drain()
			g.port.send(frame)
			var got netip.Addr
			require.True(t, l.outside.receives(func(s seen) bool {
				if s.proto == 17 && s.dst == dst && s.dport == 5000 {
					got = s.src
					return true
				}
				return false
			}))
			return got
		}
		require.NotEqual(t, hostUp4, g.ip4, "setup: the Machine's address is not the node's")
		assert.Equal(t, g.ip4, sourceOf(outside4, g.to4(outside4, 5000)), "IPv4 inside the prefix keeps the Machine's address")
		assert.Equal(t, hostUp4, sourceOf(other4, g.to4(other4, 5000)), "control: IPv4 outside it is masqueraded")
		assert.Equal(t, g.ip6, sourceOf(outside6, g.to6(outside6, 5000)), "IPv6 inside the prefix keeps the Machine's address")
		assert.Equal(t, hostUp6, sourceOf(other6, g.to6(other6, 5000)), "control: IPv6 outside it is masqueraded")
	})
}

func TestPolicy_IngressPassesWhatARuleAllowsAndDropsTheRest(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", machine.NetworkPolicy{Ingress: []machine.NetworkRule{
			allow("192.0.2.0/24", machine.ProtocolUDP, 8080, control),
			allow("2001:db8:1::/64", machine.ProtocolUDP, 8080, control),
		}})
		fromOutside4 := func(src netip.Addr, dport uint16) []byte {
			return udp4(l.upMAC, l.outsideMAC, src, g.ip4, 40000, dport)
		}
		fromOutside6 := func(src netip.Addr, dport uint16) []byte {
			return udp6(l.upMAC, l.outsideMAC, src, g.ip6, 40000, dport)
		}
		reaches := func(frame []byte, dst netip.Addr, dport uint16, ctl []byte) bool {
			return outcome(t, l.outside, g.port, frame, ctl, udpTo(dst, dport), func(s seen) bool { return s.dport == control && s.proto == 17 })
		}
		t.Run("IPv4", func(t *testing.T) {
			ctl := fromOutside4(outside4, control)
			assert.True(t, reaches(fromOutside4(outside4, 8080), g.ip4, 8080, ctl), "control: an allowed source and port")
			assert.False(t, reaches(fromOutside4(outside4, 8081), g.ip4, 8081, ctl), "a port no rule names")
			assert.False(t, reaches(fromOutside4(other4, 8080), g.ip4, 8080, ctl), "a source no rule names")
		})
		t.Run("IPv6", func(t *testing.T) {
			ctl := fromOutside6(outside6, control)
			assert.True(t, reaches(fromOutside6(outside6, 8080), g.ip6, 8080, ctl), "control: an allowed source and port")
			assert.False(t, reaches(fromOutside6(outside6, 8081), g.ip6, 8081, ctl), "a port no rule names")
			assert.False(t, reaches(fromOutside6(other6, 8080), g.ip6, 8080, ctl), "a source no rule names")
		})
	})
}

func TestPolicy_RepliesOfAnAcceptedConnectionPassAndNothingElseDoes(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		g := l.start("m", egressTo(5000))

		// The guest opens a connection; what leaves is masqueraded to a port.
		l.outside.drain()
		g.port.send(g.to4(outside4, 5000))
		var natPort uint16
		require.True(t, l.outside.receives(func(s seen) bool {
			natPort = s.sport
			return s.proto == 17 && s.dport == 5000
		}))
		require.Equal(t, uint16(40000), natPort, "setup: the connection keeps the guest's source port, which the reply names")

		// The reply goes to the node's address and is translated back to the
		// guest's, whose source port is 40000. A packet sent straight to the
		// guest from the same peer is no reply, and the policy has no ingress
		// rule for it. The two arrive at different ports of the guest.
		reply := udp4(l.upMAC, l.outsideMAC, outside4, hostUp4, 5000, natPort)
		stranger := udp4(l.upMAC, l.outsideMAC, outside4, g.ip4, 5000, 40001)
		toGuest := func(dport uint16) func(seen) bool {
			return func(s seen) bool { return s.proto == 17 && s.dst == g.ip4 && s.dport == dport }
		}
		assert.False(t, outcome(t, l.outside, g.port, stranger, reply, toGuest(40001), toGuest(40000)),
			"a packet that is not part of the connection")
		l.outside.drain()
		l.outside.send(reply)
		assert.True(t, g.port.receives(toGuest(40000)), "control: the reply of the connection the guest opened")
	})
}

// What one Machine sends another on the node is routed with the sender's own address, never
// translated to the gateway, and what the host itself sends a Machine leaves from the gateway. So a
// Machine whose ingress names the gateway admits the host and no other Machine, and one whose
// ingress names the sender admits it.
func TestPolicy_AnotherMachinesTrafficKeepsItsSourceAndOnlyTheHostsLeavesFromTheGateway(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		gateway := l.cfg.IPv4Gateway
		peer := l.start("peer", machine.NetworkPolicy{Egress: []machine.NetworkRule{allow("10.77.0.0/24", machine.ProtocolUDP, 8080)}})
		byGateway := l.start("gw", machine.NetworkPolicy{Ingress: []machine.NetworkRule{allow(gateway.String()+"/32", machine.ProtocolUDP, 8080)}})
		byPeer := l.start("named", machine.NetworkPolicy{Ingress: []machine.NetworkRule{allow(peer.ip4.String()+"/32", machine.ProtocolUDP, 8080)}})
		require.NotEqual(t, gateway, peer.ip4, "setup: the peer's address is not the gateway")

		fromPeer := func(to *guest) { peer.port.send(udp4(peer.hostMAC, peer.mac, peer.ip4, to.ip4, 40000, 8080)) }
		// fromHost sends from a socket of the host and returns its port, which tells its datagram
		// from the peer's, and the error of the send. The host's datagram meets the Machine's
		// ingress in the output hook, whose drop the kernel reports to the sending socket as EPERM.
		fromHost := func(to *guest) (uint16, error) {
			conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(to.ip4, 8080)))
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.Write([]byte("host"))
			return conn.LocalAddr().(*net.UDPAddr).AddrPort().Port(), err
		}
		// arrivals are the source address and port of each datagram to port 8080 the Machine
		// receives until the host's, which is the control that ends the wait.
		arrivals := func(at *guest, hostPort uint16) []netip.AddrPort {
			var got []netip.AddrPort
			for {
				f, ok := at.port.next(2 * time.Second)
				require.True(t, ok, "the host's datagram never arrived")
				s, ok := parse(f)
				if !ok || s.proto != 17 || s.dport != 8080 {
					continue
				}
				got = append(got, netip.AddrPortFrom(s.src, s.sport))
				if s.sport == hostPort {
					return got
				}
			}
		}

		byPeer.port.drain()
		fromPeer(byPeer)
		var src netip.Addr
		require.True(t, byPeer.port.receives(func(s seen) bool {
			src = s.src
			return s.proto == 17 && s.dport == 8080
		}), "the Machine whose ingress names the peer receives it")
		assert.Equal(t, peer.ip4, src, "the peer's datagram keeps the peer's address")

		byGateway.port.drain()
		fromPeer(byGateway)
		hostPort, err := fromHost(byGateway)
		require.NoError(t, err, "the ingress that names the gateway passes the host's datagram")
		assert.Equal(t, []netip.AddrPort{netip.AddrPortFrom(gateway, hostPort)}, arrivals(byGateway, hostPort),
			"the host's datagram arrives from the gateway, and the peer's, sent first, is dropped")

		byPeer.port.drain()
		_, err = fromHost(byPeer)
		assert.ErrorIs(t, err, unix.EPERM, "control: the ingress that names the peer drops the gateway")
		assert.False(t, byPeer.port.receives(func(s seen) bool { return s.proto == 17 && s.dport == 8080 }), "control: the ingress that names the peer drops the gateway")
	})
}

// A rule to the tap's own gateway address is how hostd admits a Machine to the egress gateway that
// listens there (naru ADR 0081 item 1): the input path follows the Machine's policy as the forward
// path does, so the rule's port of the host is reached and no other is. The rule is TCP, as the
// gateway's is.
func TestPolicy_ARuleToTheGatewayAddressReachesThatPortOfTheHostAndNoOther(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		gw := l.cfg.IPv4Gateway
		g := l.start("m", machine.NetworkPolicy{Egress: []machine.NetworkRule{allow(gw.String()+"/32", machine.ProtocolTCP, 3128)}})
		for _, port := range []int{3128, 3129} {
			ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", port))
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
		}
		// A port of the host that a SYN reaches answers it, with a SYN-ACK from a listener.
		answered := map[uint16]bool{}
		g.port.drain()
		g.port.send(syn4(g.hostMAC, g.mac, g.ip4, gw, 40001, 3129))
		g.port.send(syn4(g.hostMAC, g.mac, g.ip4, gw, 40002, 3128))
		g.port.receives(func(s seen) bool {
			if s.proto == 6 && s.src == gw {
				answered[s.sport] = true
			}
			return answered[3128]
		})
		require.True(t, answered[3128], "control: the rule's port of the host is reached")
		assert.False(t, answered[3129], "another port of the host, which no rule names, sent before the control")
	})
}

// The client's own TCP connection from the node to a Machine, whose socket carries the client's
// mark, is admitted ahead of the Machine's ingress policy, so the node agent reaches a Pod's
// declared port to pass its port-forward on to it when the policy admits nothing (ADR 0200). The
// same connection without the mark, and the client's marked UDP, still meet the policy's drop.
func TestPolicy_TheClientsMarkedTCPReachesAMachineWhoseIngressAdmitsNothing(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		const mark = 0x2000
		cfg := ipv4Only()
		cfg.ClientMark = mark
		l := newLab(t, cfg)
		g := l.start("m", machine.NetworkPolicy{})
		to := netip.AddrPortFrom(g.ip4, 7700)

		// dial opens a TCP connection to the guest's port from a socket of the host, marked with
		// markValue unless it is zero. The guest answers nothing, so a SYN that leaves is all the
		// test sees, and the dial ends at its timeout.
		dial := func(network string, markValue int) error {
			d := net.Dialer{Timeout: 200 * time.Millisecond}
			if markValue != 0 {
				d.Control = func(_, _ string, rc syscall.RawConn) error {
					var serr error
					if err := rc.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, markValue) }); err != nil {
						return err
					}
					return serr
				}
			}
			conn, err := d.Dial(network, to.String())
			if err == nil {
				_ = conn.Close()
			}
			return err
		}
		synTo := func(s seen) bool { return s.proto == 6 && s.dst == g.ip4 && s.dport == 7700 }

		g.port.drain()
		err := dial("tcp4", 0)
		var timeout net.Error
		assert.True(t, errors.As(err, &timeout) && timeout.Timeout(), "the policy's drop meets the unmarked connection's SYNs in the output hook, which the dial waits out as the node agent's did on garam-dev")
		assert.False(t, g.port.receives(synTo), "the unmarked connection does not reach the guest")

		g.port.drain()
		err = dial("udp4", mark)
		require.NoError(t, err, "a UDP dial sends nothing")
		conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(to))
		require.NoError(t, err)
		require.NoError(t, unix.SetsockoptInt(rawFD(t, conn), unix.SOL_SOCKET, unix.SO_MARK, mark))
		_, err = conn.Write([]byte("client"))
		_ = conn.Close()
		assert.ErrorIs(t, err, unix.EPERM, "the client's marked UDP meets the policy's drop")

		g.port.drain()
		_ = dial("tcp4", mark)
		assert.True(t, g.port.receives(synTo), "the client's marked connection reaches the guest's port")
	})
}

// rawFD answers the descriptor of conn's socket.
func rawFD(t *testing.T, conn *net.UDPConn) int {
	t.Helper()
	rc, err := conn.SyscallConn()
	require.NoError(t, err)
	var fd int
	require.NoError(t, rc.Control(func(f uintptr) { fd = int(f) }))
	return fd
}

package hostnet_test

import (
	"errors"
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

// What a Machine sends passes as the reply of a connection its policy admitted, with its own
// address as the source, and not otherwise.
func TestPolicy_RepliesOfAnAdmittedConnectionPassAndNothingElseDoes(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", ingressOn(8080))
		for _, family := range []struct {
			name          string
			outside, ip   netip.Addr
			to, from      func(sport, dport uint16) []byte
			anotherPortTo uint16
		}{
			{"IPv4", outside4, g.ip4,
				func(sport, dport uint16) []byte { return udp4(l.upMAC, l.outsideMAC, outside4, g.ip4, sport, dport) },
				func(sport, dport uint16) []byte { return udp4(g.hostMAC, g.mac, g.ip4, outside4, sport, dport) }, 40001},
			{"IPv6", outside6, g.ip6,
				func(sport, dport uint16) []byte { return udp6(l.upMAC, l.outsideMAC, outside6, g.ip6, sport, dport) },
				func(sport, dport uint16) []byte { return udp6(g.hostMAC, g.mac, g.ip6, outside6, sport, dport) }, 40001},
		} {
			assert.False(t, g.leaves(t, family.from(8080, 40000), family.outside, 17), "%s: before the connection is made, the same datagram is one the Machine opens", family.name)
			// Another port than the one just tried, which connection tracking may hold.
			g.port.drain()
			l.outside.send(family.to(40002, 8080))
			require.True(t, g.port.receives(udpTo(family.ip, 8080)), "%s: the setup: the connection is admitted", family.name)
			assert.True(t, g.leaves(t, family.from(8080, 40002), family.outside, 17), "%s: its reply leaves", family.name)
			assert.False(t, g.leaves(t, family.from(8080, family.anotherPortTo), family.outside, 17), "%s: a datagram to another port of the same peer does not", family.name)
		}
	})
}

// What the host itself sends a Machine leaves from the gateway, so a Machine whose ingress names
// the gateway admits the host, and one whose ingress names another address does not.
func TestPolicy_TheHostsTrafficLeavesFromTheGateway(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, ipv4Only())
		gateway := l.cfg.IPv4Gateway
		byGateway := l.start("gw", machine.NetworkPolicy{Ingress: []machine.NetworkRule{allow(gateway.String()+"/32", machine.ProtocolUDP, 8080)}})
		byOther := l.start("other", machine.NetworkPolicy{Ingress: []machine.NetworkRule{allow("10.77.0.99/32", machine.ProtocolUDP, 8080)}})
		// The host's datagram meets the Machine's ingress in the output hook, whose drop the
		// kernel reports to the sending socket as EPERM.
		fromHost := func(to *guest) error {
			conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(to.ip4, 8080)))
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.Write([]byte("host"))
			return err
		}

		byGateway.port.drain()
		require.NoError(t, fromHost(byGateway), "the ingress that names the gateway passes the host's datagram")
		assert.True(t, byGateway.port.receives(func(s seen) bool { return s.proto == 17 && s.src == gateway && s.dport == 8080 }), "and it arrives from the gateway")
		assert.ErrorIs(t, fromHost(byOther), unix.EPERM, "control: the ingress that names another address drops it")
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

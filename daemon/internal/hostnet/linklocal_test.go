package hostnet_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A neighbour solicitation is let through the tap only with hop limit 255.
func TestTap_AdmitsNeighbourDiscoveryOnlyWithHopLimit255(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", machine.NetworkPolicy{})

		target := netip.MustParseAddr("fe80::1")
		solicit := func(hop byte) []byte {
			return icmp6(g.hostMAC, g.mac, g.ip6, target, hop, typeNeighbourSolicit, append(make([]byte, 4), target.AsSlice()...))
		}
		assert.False(t, g.passesTap(t, solicit(254)), "a solicitation with hop limit 254 is dropped")
		assert.True(t, g.passesTap(t, solicit(255)), "control: the same solicitation with 255 passes")
	})
}

// The guest's IPv6 link-local address is the EUI-64 one its MAC gives (ADR 0011);
// no other link-local source passes the tap, and the EUI-64 one does.
func TestTap_AdmitsTheMachinesEUI64LinkLocalSourceAndNoOther(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", machine.NetworkPolicy{})
		const echoRequest = 128
		echo := func(from netip.Addr) []byte {
			return icmp6(g.hostMAC, g.mac, from, netip.MustParseAddr("fe80::1"), 64, echoRequest, []byte{0, 1, 0, 1})
		}
		assert.False(t, g.passesTap(t, echo(netip.MustParseAddr("fe80::dead:beef"))), "a link-local source that is not the Machine's EUI-64 address is dropped")
		assert.True(t, g.passesTap(t, echo(g.ll6)), "control: an echo request from the Machine's EUI-64 address passes")
	})
}

package hostnet

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlan_NamesTheMachinesRoutedPrefixesAtItsTap(t *testing.T) {
	r4, r6 := netip.MustParsePrefix("203.0.113.0/28"), netip.MustParsePrefix("2001:db8:100::/56")
	m := testMachine(true, true)
	m.routed = []netip.Prefix{r4, r6}

	var tap []byte
	for _, r := range rulesIn(planOf(t, m), netdev, "mcadtest") {
		tap = append(tap, r.raw...)
	}
	for _, p := range m.routed {
		assert.True(t, bytes.Contains(tap, p.Addr().AsSlice()), "the tap admits a source in %s", p)
	}
	var bareTap []byte
	for _, r := range rulesIn(planOf(t, testMachine(true, true)), netdev, "mcadtest") {
		bareTap = append(bareTap, r.raw...)
	}
	assert.False(t, bytes.Contains(bareTap, r4.Addr().AsSlice()), "control: a Machine with no routed prefix admits none")
}

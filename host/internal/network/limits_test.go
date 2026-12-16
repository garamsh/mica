package network_test

import (
	"context"
	"math/bits"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/network"
)

// machinesWithLimits is a host holding its Machines to 20 Mbit/s and 256 connections unless asked,
// and to 40 Mbit/s and 512 at most: 10.0.0.9 asks for nothing, 10.0.0.10 for less of both,
// 10.0.0.11 for more than the most of both, and 10.0.0.3 is a network's member.
func machinesWithLimits() network.Config {
	c := machinesWithGateway()
	c.Networks = []network.Network{{Name: "a", Prefix: pfx("10.8.0.0/16")}}
	c.Members = []network.Member{{Network: "a", Address: addr("10.0.0.3")}}
	c.Machines = []network.Machine{
		{Address: addr("10.0.0.9")},
		{Address: addr("10.0.0.10"), Limits: network.Limits{BandwidthMbps: 5, Connections: 64}},
		{Address: addr("10.0.0.11"), Limits: network.Limits{BandwidthMbps: 100, Connections: 4096}},
		{Address: addr("10.0.0.3"), Limits: network.Limits{BandwidthMbps: 5, Connections: 64}},
	}
	c.Limits = network.Limits{BandwidthMbps: 20, Connections: 256}
	c.MaxLimits = network.Limits{BandwidthMbps: 40, Connections: 512}
	return c
}

func TestRuleset_MachinesWithLimits(t *testing.T) {
	golden(t, "machines-limits.nft", network.Ruleset(machinesWithLimits()))
}

var (
	connsRule = regexp.MustCompile(`ip saddr \{ ([^}]*) \} ct state new add @conns_(\d+) \{ ip saddr ct count over (\d+) \} add @connection_tries \{ ip saddr \} counter drop comment "a Machine over its connections"`)
	rateRule  = regexp.MustCompile(`ip saddr \{ ([^}]*) \} update @rate_(\d+) \{ ip saddr limit rate over (\d+) bytes/second burst (\d+) bytes \} counter drop comment "a Machine over its bandwidth"`)
)

// heldTo reads the chain machine_limits for the connections and the rate in bytes per second each
// address is held to, from rules whose set and threshold agree.
func heldTo(t *testing.T, tb *table) (conns, rates map[string]int) {
	t.Helper()
	conns, rates = map[string]int{}, map[string]int{}
	ch, ok := tb.chains["machine_limits"]
	require.True(t, ok, "the table has the chain machine_limits")
	read := func(m []string, into map[string]int) {
		n, _ := strconv.Atoi(m[3])
		for _, a := range regexp.MustCompile(`[0-9.]+`).FindAllString(m[1], -1) {
			_, twice := into[a]
			require.False(t, twice, "%s is held by one rule of a kind", a)
			into[a] = n
		}
	}
	for _, l := range ch.lines {
		if m := connsRule.FindStringSubmatch(l); m != nil {
			require.Equal(t, m[2], m[3], "the set is named for the number it counts to: %s", l)
			read(m, conns)
		}
		if m := rateRule.FindStringSubmatch(l); m != nil {
			mbps, _ := strconv.Atoi(m[2])
			require.Equal(t, strconv.Itoa(mbps*125_000), m[3], "the set is named for the Mbit/s its rule meters: %s", l)
			read(m, rates)
		}
	}
	return conns, rates
}

func TestRuleset_EachMachineIsHeldToItsLimitsBoundedByTheHosts(t *testing.T) {
	conns, rates := heldTo(t, parseTable(t, network.Ruleset(machinesWithLimits())))
	assert.Equal(t, map[string]int{"10.0.0.9": 256, "10.0.0.10": 64, "10.0.0.11": 512}, conns,
		"none asked takes the host's, less asked is kept, more asked is held to the host's most, and a member is held to none")
	assert.Equal(t, map[string]int{"10.0.0.9": 2_500_000, "10.0.0.10": 625_000, "10.0.0.11": 5_000_000}, rates,
		"20, 5 and 40 Mbit/s in bytes per second")
}

func TestRuleset_AHostWithNoLimitsHoldsNoMachineToOne(t *testing.T) {
	c := machinesWithLimits()
	c.Limits, c.MaxLimits = network.Limits{}, network.Limits{}
	conns, rates := heldTo(t, parseTable(t, network.Ruleset(c)))
	assert.Equal(t, map[string]int{"10.0.0.10": 64, "10.0.0.11": 4096}, conns, "only what a Machine asked for")
	assert.Equal(t, map[string]int{"10.0.0.10": 625_000, "10.0.0.11": 12_500_000}, rates)
}

// takenByTheKernel is the kernel's check of a byte limit (net/netfilter/nft_limit.c, nft_limit_init):
// its nanoseconds per second times its rate and burst, the size of its bucket, fits 64 bits.
func takenByTheKernel(rate, burst uint64) bool {
	sum, carry := bits.Add64(rate, burst, 0)
	hi, _ := bits.Mul64(1_000_000_000, sum)
	return carry == 0 && hi == 0
}

func TestRuleset_TheMostRateAHostTakesIsARuleTheKernelTakes(t *testing.T) {
	ruleAt := func(mbps uint32) (rate, burst uint64) {
		c := machinesWithLimits()
		c.Machines = []network.Machine{{Address: addr("10.0.0.9")}}
		c.Limits = network.Limits{BandwidthMbps: mbps, Connections: 256}
		c.MaxLimits = c.Limits
		for _, l := range parseTable(t, network.Ruleset(c)).chains["machine_limits"].lines {
			if m := rateRule.FindStringSubmatch(l); m != nil {
				rate, _ = strconv.ParseUint(m[3], 10, 64)
				burst, _ = strconv.ParseUint(m[4], 10, 64)
			}
		}
		require.NotZero(t, rate, "the chain meters the Machine at %d Mbit/s", mbps)
		return rate, burst
	}
	assert.True(t, takenByTheKernel(ruleAt(network.MaxBandwidthMbps)), "the bound of --machine-bandwidth-max")
	assert.False(t, takenByTheKernel(ruleAt(131_177)), "control: past the kernel's most, which nft -f refuses whole")
}

func TestRuleset_NoMachineReachesAMailPort(t *testing.T) {
	c := machinesWithLimits()
	c.Limits, c.MaxLimits = network.Limits{}, network.Limits{}
	c.Machines = machinesAt("10.0.0.9", "10.0.0.3")
	tb := parseTable(t, network.Ruleset(c))
	for _, tc := range []struct {
		name string
		p    packet
		want verdict
	}{
		{"a Machine to port 25", packet{in: "tap9", src: "10.0.0.9", dst: "1.1.1.1", dport: 25}, verdict{false, "a Machine to a mail port"}},
		{"a Machine to port 465", packet{in: "tap9", src: "10.0.0.9", dst: "1.1.1.1", dport: 465}, verdict{false, "a Machine to a mail port"}},
		{"a Machine to port 587", packet{in: "tap9", src: "10.0.0.9", dst: "1.1.1.1", dport: 587}, verdict{false, "a Machine to a mail port"}},
		{"control: a Machine to port 443", packet{in: "tap9", src: "10.0.0.9", dst: "1.1.1.1", dport: 443}, verdict{true, "policy accept"}},
		{"control: a network's member to port 25", packet{in: "tap3", src: "10.0.0.3", dst: "1.1.1.1", dport: 25}, verdict{true, "policy accept"}},
	} {
		assert.Equal(t, tc.want, tb.judge("machine_limits", tc.p), tc.name)
	}
	for _, tc := range []struct {
		name string
		p    packet
		want verdict
	}{
		{"the gateway to port 25", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 25, skuid: "6004"}, verdict{false, "the gateway to a mail port"}},
		{"the gateway to port 587", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 587, skuid: "6004"}, verdict{false, "the gateway to a mail port"}},
		{"control: the gateway to port 443", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 443, skuid: "6004"}, verdict{true, "policy accept"}},
		{"control: another user of the host to port 25", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 25, skuid: "0"}, verdict{true, "policy accept"}},
	} {
		assert.Equal(t, tc.want, tb.judge("output", tc.p), tc.name)
	}
}

func TestRuleset_HoldsTheGatewayUserTheHostGaveToNoMailPort(t *testing.T) {
	c := machinesWithLimits()
	c.GatewayUID = 991
	tb := parseTable(t, network.Ruleset(c))
	assert.Equal(t, verdict{false, "the gateway to a mail port"}, tb.judge("output", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 25, skuid: "991"}),
		"the ID the host gave the gateway's user is the one held, whatever it is (ADR 0151)")
	assert.Equal(t, verdict{true, "policy accept"}, tb.judge("output", packet{src: "192.168.0.5", dst: "1.1.1.1", dport: 25, skuid: "6004"}),
		"control: another ID, the one mvm-egress had, is not")
}

func TestRuleset_AHostWithNoGatewayHasNoOutputChain(t *testing.T) {
	c := machinesWithLimits()
	c.Gateway = netip.Addr{}
	tb := parseTable(t, network.Ruleset(c))
	assert.NotContains(t, tb.chains, "output")
	assert.Contains(t, tb.chains, "machine_limits", "control: the Machines are still limited")
}

func TestManager_AdmitsAMachineWithItsLimitsAndTakesThemFromTheListAtStart(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	m.Base.Limits, m.Base.MaxLimits = network.Limits{BandwidthMbps: 20, Connections: 256}, network.Limits{BandwidthMbps: 40, Connections: 512}
	ctx := context.Background()

	require.NoError(t, m.Adopt(ctx, func(context.Context) ([]network.Machine, error) {
		return []network.Machine{{Address: addr("10.0.0.9"), Limits: network.Limits{Connections: 64}}, {Address: addr("10.0.0.10")}}, nil
	}))
	conns, rates := heldTo(t, parseTable(t, f.table))
	assert.Equal(t, map[string]int{"10.0.0.9": 64, "10.0.0.10": 256}, conns, "a Machine adopted at start takes the limits its microVM was created with")
	assert.Equal(t, map[string]int{"10.0.0.9": 2_500_000, "10.0.0.10": 2_500_000}, rates)

	require.NoError(t, m.Admit(ctx, network.Limits{BandwidthMbps: 5}, addr("10.0.0.11")))
	_, rates = heldTo(t, parseTable(t, f.table))
	assert.Equal(t, 625_000, rates["10.0.0.11"], "an admitted Machine is held to its own rate")
	before := len(f.calls)
	require.NoError(t, m.Admit(ctx, network.Limits{BandwidthMbps: 5}, addr("10.0.0.11")))
	assert.Len(t, f.calls, before, "admitted again with the same limits, nothing changes")
	require.NoError(t, m.Admit(ctx, network.Limits{BandwidthMbps: 10}, addr("10.0.0.11")))
	_, rates = heldTo(t, parseTable(t, f.table))
	assert.Equal(t, 1_250_000, rates["10.0.0.11"], "admitted again with other limits, it is held to those")
}

func TestRuleset_EachMachinesDroppedTriesAreCountedByItsAddress(t *testing.T) {
	tb := parseTable(t, network.Ruleset(machinesWithLimits()))
	for _, set := range []string{network.TriesMail, network.TriesConnections} {
		_, ok := tb.sets[set]
		assert.True(t, ok, "the table has the set %s", set)
	}
	var mail, conns int
	for _, l := range tb.chains["machine_limits"].lines {
		switch {
		case strings.Contains(l, `"a Machine to a mail port"`):
			mail++
			assert.Contains(t, l, "add @mail_tries { ip saddr } counter drop", "a mail port's drop counts the Machine's try")
		case strings.Contains(l, `"a Machine over its connections"`):
			conns++
			assert.Contains(t, l, "add @connection_tries { ip saddr } counter drop", "a connection's drop counts the Machine's try")
		case strings.Contains(l, "@mail_tries") || strings.Contains(l, "@connection_tries"):
			t.Errorf("only the drops of a mail port and of a connection count tries: %q", l)
		}
	}
	assert.Equal(t, 1, mail)
	assert.Equal(t, 3, conns, "one rule per number of connections in use")
}

func TestManager_ReadsEachMachinesTriesFromTheTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "tries.json"))
	require.NoError(t, err)
	f := &fakeRunner{lists: map[string][]byte{network.TriesMail: raw, network.TriesConnections: []byte(`{"nftables": [{"set": {"name": "connection_tries"}}]}`)}}
	m := newManager(f, &fakeTunnel{}, "")
	ctx := context.Background()

	got, err := m.Tries(ctx)
	require.NoError(t, err)
	assert.Empty(t, got, "before a table holds a Machine there is no set to read")
	assert.Empty(t, f.calls, "and nft is not asked")

	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.2")))
	got, err = m.Tries(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[netip.Addr]network.Tries{addr("10.0.0.2"): {Mail: 7}, addr("10.0.0.9"): {}}, got, "nft's own answer for a set, as nft 1.0.9 writes it")

	f.lists[network.TriesConnections] = []byte(`{"nftables": [{"set": {"name": "connection_tries", "elem": [{"elem": {"val": "10.0.0.2", "counter": {"packets": 3, "bytes": 180}}}]}}]}`)
	got, err = m.Tries(ctx)
	require.NoError(t, err)
	assert.Equal(t, network.Tries{Mail: 7, Connections: 3}, got[addr("10.0.0.2")])

	f.lists[network.TriesMail] = []byte(`{"nftables": [{"set": {"name": "mail_tries", "elem": [{"elem": {"val": "not an address", "counter": {"packets": 1}}}]}}]}`)
	_, err = m.Tries(ctx)
	assert.Error(t, err, "an element that is no address is an error, not a Machine with no tries")
}

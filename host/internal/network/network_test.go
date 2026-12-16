package network_test

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/garamsh/mvmd/host/internal/network"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// machinesAt are Machines at the addresses, each asking for no egress limits.
func machinesAt(addrs ...string) []network.Machine {
	out := make([]network.Machine, len(addrs))
	for i, a := range addrs {
		out[i] = network.Machine{Address: addr(a)}
	}
	return out
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }
func addr(s string) netip.Addr  { return netip.MustParseAddr(s) }

// twoNetworks is two networks on one host whose microVMs' addresses are both in the Machine prefix
// 10.0.0.0/24, which mvmd assigns from, and whose prefixes are apart.
func twoNetworks() network.Config {
	return network.Config{
		Networks: []network.Network{
			{Name: "b", Prefix: pfx("10.9.0.0/16")},
			{Name: "a", Prefix: pfx("10.8.0.0/16"), Endpoint: addr("10.8.0.2"), Remote: []netip.Prefix{pfx("10.0.2.7/32"), pfx("10.8.2.0/24"), pfx("10.8.2.5/32")}},
		},
		Members: []network.Member{
			{Network: "a", Address: addr("10.0.0.3")},
			{Network: "b", Address: addr("10.0.0.4")},
		},
		Management: pfx("172.16.0.0/24"),
		TapPrefix:  "tap",
		Egress:     "eth0",
	}
}

func TestRuleset_TwoNetworks(t *testing.T) {
	golden(t, "two-networks.nft", network.Ruleset(twoNetworks()))
}

func TestRuleset_NoNetworkIsClosed(t *testing.T) {
	golden(t, "empty.nft", network.Ruleset(network.Config{TapPrefix: "tap"}))
}

func TestRuleset_SetsHoldNoOverlap(t *testing.T) {
	// nft refuses a set with overlapping intervals; a remote member inside the prefix, or a member
	// named twice, is written once.
	c := twoNetworks()
	c.Networks[1].Remote = append(c.Networks[1].Remote, pfx("10.8.9.9/32"), pfx("10.8.2.0/24"))
	tb := parseTable(t, network.Ruleset(c))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.3/32"), pfx("10.0.2.7/32"), pfx("10.8.0.0/16")}, tb.sets["net_a"])
}

func TestRuleset_NetworksAreSetsNotPrefixes(t *testing.T) {
	tb := parseTable(t, network.Ruleset(twoNetworks()))
	const gateway = "10.0.0.1"
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		// Both microVMs' addresses are in 10.0.0.0/24, which no prefix of a network holds: only the sets tell them apart.
		{"a to b by address", packet{in: "tap1", out: "tap2", src: "10.0.0.3", dst: "10.0.0.4"}, false, "a to another network"},
		{"b to a by address", packet{in: "tap2", out: "tap1", src: "10.0.0.4", dst: "10.0.0.3"}, false, "b to another network"},
		{"a to the egress", packet{in: "tap1", out: "eth0", src: "10.0.0.3", dst: "198.51.100.1"}, true, "a egress"},
		{"a to management", packet{in: "tap1", out: "eth1", src: "10.0.0.3", dst: "172.16.0.9"}, false, "a to management"},
		{"an address of no member", packet{in: "tap1", out: "tap2", src: "10.0.0.3", dst: "10.0.0.9"}, false, "policy drop"},
		{"a reply", packet{in: "tap2", out: "tap1", src: "10.0.0.4", dst: "10.0.0.3", established: true}, true, ""},
		{"management to a's endpoint", packet{in: "eth1", out: "tap1", src: "172.16.0.9", dst: "10.8.0.2"}, true, ""},
		{"management to b", packet{in: "eth1", out: "tap2", src: "172.16.0.9", dst: "10.0.0.4"}, false, "policy drop"},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		if tc.rule != "" {
			assert.Equal(t, tc.rule, got.rule, tc.name)
		}
	}
	_ = gateway
}

func TestRuleset_RemoteMembers(t *testing.T) {
	tb := parseTable(t, network.Ruleset(twoNetworks()))
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		{"to a remote address of a", packet{in: "tap1", out: "wg-naru", src: "10.0.0.3", dst: "10.0.2.7"}, true, "a inside its set"},
		{"from a remote address of a", packet{in: "wg-naru", out: "tap1", src: "10.0.2.7", dst: "10.0.0.3"}, true, "a inside its set"},
		{"b to a remote member of a", packet{in: "tap2", out: "wg-naru", src: "10.0.0.4", dst: "10.0.2.7"}, false, "b to another network"},
		{"a remote member of a to b", packet{in: "wg-naru", out: "tap2", src: "10.0.2.7", dst: "10.0.0.4"}, false, "a to another network"},
		{"a to an address that is nobody's", packet{in: "tap1", out: "wg-naru", src: "10.0.0.3", dst: "10.0.2.99"}, false, "policy drop"},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		assert.Equal(t, tc.rule, got.rule, tc.name)
	}
}

func TestRuleset_ForgedSource(t *testing.T) {
	tb := parseTable(t, network.Ruleset(twoNetworks()))
	for _, tc := range []struct {
		name   string
		src    string
		accept bool
	}{
		{"a's own address", "10.0.0.3", true},
		{"an address no member holds", "10.0.0.77", false},
		{"a free address in the network's prefix", "10.8.200.1", false},
		{"a remote member's address", "10.0.2.7", false},
		{"an address of a remote prefix", "10.8.2.5", false},
		{"the management plane", "172.16.0.9", false},
	} {
		got := tb.judge("forward", packet{in: "tap1", out: "tap1", src: tc.src, dst: "10.0.0.3"})
		assert.Equal(t, tc.accept, got.accept, tc.name)
		if !tc.accept {
			assert.Equal(t, "forged source", got.rule, tc.name)
		}
	}
	// The same sources arriving by the tunnel are not from a tap: the peer's allowed IPs bound them.
	assert.True(t, tb.judge("forward", packet{in: "wg-naru", out: "tap1", src: "10.0.2.7", dst: "10.0.0.3"}).accept)
}

func TestRuleset_NoMemberAcceptsNoTapSource(t *testing.T) {
	c := twoNetworks()
	c.Members = nil
	tb := parseTable(t, network.Ruleset(c))
	got := tb.judge("forward", packet{in: "tap1", out: "tap1", src: "10.8.1.7", dst: "10.8.1.8"})
	assert.False(t, got.accept)
	assert.Equal(t, "forged source", got.rule)
}

func TestRuleset_InputChain(t *testing.T) {
	tb := parseTable(t, network.Ruleset(twoNetworks()))
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		{"a microVM to the gateway address", packet{in: "tap1", src: "10.0.0.3", dst: "10.0.0.1"}, false, "microVM to the host"},
		{"a microVM to the host's management address", packet{in: "tap1", src: "10.0.0.3", dst: "172.16.0.1"}, false, "microVM to the host"},
		{"a microVM of b to the gateway address", packet{in: "tap2", src: "10.0.0.4", dst: "10.0.0.1"}, false, "microVM to the host"},
		{"a reply of the host to a microVM's connection", packet{in: "tap1", src: "10.0.0.3", dst: "10.0.0.1", established: true}, true, ""},
		{"a remote member by the tunnel to the host", packet{in: "wg-naru", src: "10.0.2.7", dst: "10.0.0.1"}, false, "a to the host"},
		{"the management plane to the host", packet{in: "eth1", src: "172.16.0.9", dst: "172.16.0.1"}, true, "policy accept"},
		{"a peer's handshake", packet{in: "eth0", src: "192.0.2.2", dst: "192.0.2.1"}, true, "policy accept"},
	} {
		got := tb.judge("input", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		if tc.rule != "" {
			assert.Equal(t, tc.rule, got.rule, tc.name)
		}
	}
}

func TestRuleset_OnlyAProxyHostsMeshAddressReachesAMicroVM(t *testing.T) {
	c := twoNetworks()
	c.Peers = []network.Peer{
		{Name: "proxy", PublicKey: "p", Mesh: addr("10.99.0.3"), Proxy: true},
		{Name: "machines", PublicKey: "m", Mesh: addr("10.99.0.4")},
		{Name: "no-mesh", PublicKey: "n"},
	}
	tb := parseTable(t, network.Ruleset(c))
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		{"a proxy host to a microVM", packet{in: "wg-naru", out: "tap1", src: "10.99.0.3", dst: "10.0.0.3", dport: 8080}, true, "a proxy to a microVM"},
		{"another host to a microVM", packet{in: "wg-naru", out: "tap1", src: "10.99.0.4", dst: "10.0.0.3", dport: 8080}, false, "a host to a microVM"},
		{"a proxy host past a microVM", packet{in: "wg-naru", out: "eth0", src: "10.99.0.3", dst: "192.0.2.9"}, false, "a host to a microVM"},
		{"a microVM's reply to a proxy", packet{in: "tap1", out: "wg-naru", src: "10.0.0.3", dst: "10.99.0.3", established: true}, true, ""},
		{"the control: a remote member of a to a local one", packet{in: "wg-naru", out: "tap1", src: "10.0.2.7", dst: "10.0.0.3"}, true, "a inside its set"},
		{"the forward chain's other drops still count", packet{in: "tap1", out: "tap2", src: "10.0.0.3", dst: "10.0.0.4"}, false, "a to another network"},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		if tc.rule != "" {
			assert.Equal(t, tc.rule, got.rule, tc.name)
		}
	}
	assert.Equal(t, []netip.Prefix{pfx("10.99.0.3/32"), pfx("10.99.0.4/32")}, tb.sets["mesh_hosts"])
	assert.Equal(t, []netip.Prefix{pfx("10.99.0.3/32")}, tb.sets["mesh_proxies"])
}

func TestRuleset_NoProxyHostLeavesEveryHostsMeshAddressDropped(t *testing.T) {
	c := twoNetworks()
	c.Peers = []network.Peer{{Name: "machines", PublicKey: "m", Mesh: addr("10.99.0.4")}}
	rules := network.Ruleset(c)
	assert.NotContains(t, rules, "mesh_proxies", "an empty set is not written")
	tb := parseTable(t, rules)
	assert.Equal(t, "a host to a microVM", tb.judge("forward", packet{in: "wg-naru", out: "tap1", src: "10.99.0.4", dst: "10.0.0.3"}).rule)

	c.Peers = nil
	assert.NotContains(t, network.Ruleset(c), "mesh_hosts", "no peer with a mesh address writes no rule")
	c.Peers = []network.Peer{{Name: "machines", PublicKey: "m", Mesh: addr("10.99.0.4")}}
	c.TapPrefix = ""
	assert.NotContains(t, network.Ruleset(c), "mesh_hosts", "nor a host with no taps")
}

type call struct {
	stdin string
	argv  []string
}

// fakeRunner models nft: a script is committed whole or not at all, so table is the last script
// that succeeded. failNth makes the numbered calls (from 1) fail.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []call
	fail    bool
	failNth map[int]bool
	table   string
	// lists answers `nft -j list set inet naru <set>` by the set's name.
	lists map[string][]byte
}

func (f *fakeRunner) Run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{string(stdin), append([]string{name}, args...)})
	if f.fail || f.failNth[len(f.calls)] {
		return nil, errors.New(name + " failed")
	}
	if strings.Contains(string(stdin), "add table") {
		f.table = string(stdin)
	}
	if len(args) == 6 && args[1] == "list" {
		return f.lists[args[5]], nil
	}
	return nil, nil
}

func (f *fakeRunner) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.table
}

// lastScript is the script of the latest call, a refresh of the leased set included.
func (f *fakeRunner) lastScript() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1].stdin
}

// fakeTunnel is the Tunnel of the tests: it records the peers it was set to.
type fakeTunnel struct {
	peers   []network.Peer
	mesh    netip.Addr
	fail    bool
	sets    int
	failNth map[int]bool // the numbered calls of Set (from 1) fail
}

func (f *fakeTunnel) PublicKey() string { return "PUBLIC" }
func (f *fakeTunnel) Port() int         { return 51820 }
func (f *fakeTunnel) Set(mesh netip.Addr, p []network.Peer) error {
	f.sets++
	if f.fail || f.failNth[f.sets] {
		return errors.New("tunnel failed")
	}
	f.peers, f.mesh = p, mesh
	return nil
}

func newManager(f *fakeRunner, tun *fakeTunnel, state string) *network.Manager {
	c := twoNetworks()
	return &network.Manager{
		Run: f, Tunnel: tun, State: state,
		Base: network.Config{Management: c.Management, TapPrefix: "tap", Egress: "eth0"},
	}
}

func TestManager_AppliesTheWholeStateOnEveryChange(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16"), Remote: []netip.Prefix{pfx("10.0.2.7/32")}}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	peers := []network.Peer{{PublicKey: "KEYONE", Prefixes: []netip.Prefix{pfx("10.8.2.0/24")}}}
	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, peers))

	assert.Equal(t, []string{"nft", "-f", "-"}, f.calls[len(f.calls)-1].argv)
	tb := parseTable(t, f.last())
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.3/32"), pfx("10.0.2.7/32"), pfx("10.8.0.0/16")}, tb.sets["net_a"], "the member and the remote member are in the set")
	assert.Equal(t, peers, tun.peers, "the tunnel was given the whole peer list")
	for _, c := range f.calls {
		assert.Equal(t, "nft", c.argv[0], "the host runs nothing but nft")
	}

	require.NoError(t, m.Detach(ctx, addr("10.0.0.3")))
	assert.NotContains(t, parseTable(t, f.last()).sets["net_a"], pfx("10.0.0.3/32"), "a detached member is no longer in the set")
}

func TestManager_Refusals(t *testing.T) {
	m := newManager(&fakeRunner{}, &fakeTunnel{}, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))

	assert.ErrorIs(t, m.Declare(ctx, network.Network{Name: "b", Prefix: pfx("10.8.5.0/24")}), network.ErrOverlap)
	assert.ErrorIs(t, m.Attach(ctx, network.Member{Network: "z", Address: addr("10.0.0.3")}), network.ErrUnknownNetwork)
	_, ok := m.Network("b")
	assert.False(t, ok, "a refused network is not kept")

	// An address outside the prefix is the normal case: mvmd chose it from the Machine prefix.
	assert.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
}

func TestManager_AFailedApplyChangesNothing(t *testing.T) {
	f, tun := &fakeRunner{fail: true}, &fakeTunnel{}
	m := newManager(f, tun, "")
	assert.Error(t, m.Declare(context.Background(), network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	assert.Empty(t, m.Networks())

	f.fail, tun.fail = false, true
	assert.Error(t, m.Declare(context.Background(), network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	assert.Empty(t, m.Networks())
}

func TestManager_RemoveDropsTheNetworkAndItsMembers(t *testing.T) {
	f := &fakeRunner{}
	m := newManager(f, &fakeTunnel{}, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.Remove(ctx, "a"))
	assert.Empty(t, m.Networks())
	assert.Empty(t, m.Members())
	assert.NotContains(t, f.last(), "10.0.0.3")
	assert.NoError(t, m.Remove(ctx, "a"), "removing an absent network is not an error")
}

func TestManager_TunnelInfo(t *testing.T) {
	m := newManager(&fakeRunner{}, &fakeTunnel{}, "")
	got, ok := m.TunnelInfo()
	assert.True(t, ok)
	assert.Equal(t, network.TunnelInfo{PublicKey: "PUBLIC", Port: 51820}, got)

	m.Tunnel = nil
	_, ok = m.TunnelInfo()
	assert.False(t, ok, "a host with no tunnel has no key to report")
}

func TestManager_StateSurvivesARestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "hostd", "networks.json")
	ctx := context.Background()
	f1, tun1 := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f1, tun1, state)
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16"), Endpoint: addr("10.8.0.2"), Remote: []netip.Prefix{pfx("10.0.2.7/32")}}))
	require.NoError(t, m.Declare(ctx, network.Network{Name: "b", Prefix: pfx("10.9.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "b", Address: addr("10.0.0.4")}))
	peers := []network.Peer{{Name: "h2", PublicKey: "KEYTWO", Endpoint: netip.MustParseAddrPort("192.0.2.2:51820"), Prefixes: []netip.Prefix{pfx("10.0.2.0/24"), pfx("10.8.2.0/24")}}}
	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, peers))
	require.NoError(t, m.Detach(ctx, addr("10.0.0.4")))

	st, err := os.Stat(state)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	left, err := os.ReadDir(filepath.Dir(state))
	require.NoError(t, err)
	assert.Len(t, left, 1, "no temporary file is left beside the state")

	// A new Manager, as after the daemon restarts: it holds nothing until Load, and then the same state, applied.
	f2, tun2 := &fakeRunner{}, &fakeTunnel{}
	again := newManager(f2, tun2, state)
	assert.Empty(t, again.Networks())
	require.NoError(t, again.Load(ctx))
	assert.Equal(t, m.Networks(), again.Networks())
	assert.Equal(t, m.Members(), again.Members())
	assert.Equal(t, m.Peers(), again.Peers())
	assert.Equal(t, f1.last(), f2.last(), "the ruleset applied at start is the one applied before")
	assert.Equal(t, peers, tun2.peers, "the tunnel was given the peers again")
}

func TestManager_LoadWithNoStateClosesTheHost(t *testing.T) {
	f := &fakeRunner{}
	m := newManager(f, &fakeTunnel{}, filepath.Join(t.TempDir(), "networks.json"))
	require.NoError(t, m.Load(context.Background()))
	require.Len(t, f.calls, 1, "the empty ruleset is applied")
	assert.Contains(t, f.last(), "policy drop")

	bad := filepath.Join(t.TempDir(), "networks.json")
	require.NoError(t, os.WriteFile(bad, []byte("{"), 0o600))
	assert.Error(t, newManager(&fakeRunner{}, &fakeTunnel{}, bad).Load(context.Background()))
}

func TestManager_AFailedWriteOfTheStateUndoesTheChange(t *testing.T) {
	// The state's directory is a file, so it cannot be written.
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	f := &fakeRunner{}
	m := newManager(f, &fakeTunnel{}, filepath.Join(blocker, "networks.json"))
	err := m.Declare(context.Background(), network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")})
	assert.Error(t, err)
	assert.Empty(t, m.Networks())
	assert.NotContains(t, f.last(), "net_a", "the host runs the state it had")
}

func TestLoadKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hostd", "wg.key")
	key, err := network.LoadKey(path)
	require.NoError(t, err)
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	dst, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dst.Mode().Perm())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, base64.StdEncoding.EncodeToString(key[:])+"\n", string(raw))

	again, err := network.LoadKey(path)
	require.NoError(t, err)
	assert.Equal(t, key, again, "a second start keeps the key")

	other, err := network.LoadKey(filepath.Join(dir, "other.key"))
	require.NoError(t, err)
	assert.NotEqual(t, key, other, "each host makes a key of its own")
	_, err = wgtypes.NewKey(other[:])
	assert.NoError(t, err)
}

func TestLoadKey_Refusals(t *testing.T) {
	dir := t.TempDir()
	open := filepath.Join(dir, "open.key")
	require.NoError(t, os.WriteFile(open, []byte("x\n"), 0o640))
	_, err := network.LoadKey(open)
	assert.ErrorContains(t, err, "0600", "a key others can read is refused")

	junk := filepath.Join(dir, "junk.key")
	require.NoError(t, os.WriteFile(junk, []byte("secret-looking-junk\n"), 0o600))
	_, err = network.LoadKey(junk)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-looking-junk", "an error never carries the file's contents")
}

func TestManager_ADeclarationThatChangesNothingReplacesNoTable(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	n := network.Network{Name: "a", Prefix: pfx("10.8.0.0/16"), Remote: []netip.Prefix{pfx("10.0.2.7/32"), pfx("10.0.2.8/32")}}
	peers := []network.Peer{{PublicKey: "KEYONE", Prefixes: []netip.Prefix{pfx("10.8.2.0/24"), pfx("10.8.3.0/24")}}}
	require.NoError(t, m.Declare(ctx, n))
	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, peers))
	before := len(f.calls)

	// The same, in another order: the table's counters are not reset by it.
	n.Remote = []netip.Prefix{pfx("10.0.2.8/32"), pfx("10.0.2.7/32")}
	peers[0].Prefixes = []netip.Prefix{pfx("10.8.3.0/24"), pfx("10.8.2.0/24")}
	require.NoError(t, m.Declare(ctx, n))
	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, peers))
	assert.Len(t, f.calls, before, "nothing changed, so nft ran no more")

	n.Remote = n.Remote[:1]
	require.NoError(t, m.Declare(ctx, n))
	assert.Len(t, f.calls, before+1, "a change is applied")
}

// held declares network a with one member and one peer and returns the table and peers the host holds.
func held(t *testing.T, f *fakeRunner, tun *fakeTunnel, m *network.Manager) (string, []network.Peer) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, []network.Peer{{PublicKey: "KEYONE", Prefixes: []netip.Prefix{pfx("10.8.2.0/24")}}}))
	return f.table, tun.peers
}

func TestManager_AChangeTheTunnelRefusesLeavesTheOldTable(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	table, peers := held(t, f, tun, m)

	// The next ruleset commits, then the tunnel refuses; the host is put back by one more transaction.
	tun.failNth = map[int]bool{tun.sets + 1: true}
	err := m.Attach(context.Background(), network.Member{Network: "a", Address: addr("10.0.0.9")})
	require.Error(t, err)
	assert.ErrorContains(t, err, "set the tunnel's peers")
	assert.NotContains(t, err.Error(), "roll back")
	assert.Equal(t, table, f.table, "the host holds the table it had")
	assert.Equal(t, peers, tun.peers)
	assert.Len(t, m.Members(), 1)
}

func TestManager_AWriteOfTheStateThatFailsLeavesTheOldTable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	table, peers := held(t, f, tun, m)

	m.State = filepath.Join(blocker, "networks.json")
	err := m.Attach(context.Background(), network.Member{Network: "a", Address: addr("10.0.0.9")})
	require.Error(t, err)
	assert.ErrorContains(t, err, "write "+m.State)
	assert.Equal(t, table, f.table, "the host holds the table it had")
	assert.Equal(t, peers, tun.peers)
	assert.Len(t, m.Members(), 1)
}

func TestManager_ARollbackThatFailsToo(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	table, _ := held(t, f, tun, m)

	// The change commits, the tunnel refuses, and the rollback's nft fails as well.
	f.failNth = map[int]bool{len(f.calls) + 2: true}
	tun.failNth = map[int]bool{tun.sets + 1: true}
	err := m.Attach(context.Background(), network.Member{Network: "a", Address: addr("10.0.0.9")})
	require.Error(t, err)
	assert.ErrorContains(t, err, "set the tunnel's peers")
	assert.ErrorContains(t, err, "roll back to the previous state")
	assert.NotEqual(t, table, f.table, "the host holds the new table, which the error says")
	assert.Len(t, m.Members(), 1, "the manager holds the previous state")

	// What the host holds is unknown, so the same state is applied again and not skipped as unchanged.
	f.failNth, tun.failNth = nil, nil
	before := len(f.calls)
	require.NoError(t, m.Detach(context.Background(), addr("10.0.0.99")))
	assert.Greater(t, len(f.calls), before, "the next change is applied although it changes nothing")
	assert.Equal(t, table, f.table, "the host is back to the manager's state")
}

func TestManager_AnRefusedRulesetChangesNothing(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	table, peers := held(t, f, tun, m)

	before := len(f.calls)
	f.failNth = map[int]bool{before + 1: true}
	err := m.Attach(context.Background(), network.Member{Network: "a", Address: addr("10.0.0.9")})
	require.Error(t, err)
	assert.ErrorContains(t, err, "apply the ruleset")
	assert.Equal(t, table, f.table)
	assert.Equal(t, peers, tun.peers)
	assert.Len(t, f.calls, before+1, "a refused ruleset is not followed by a rollback")
}

func TestManager_ReconcileDropsTheMembersNoMachineHolds(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Declare(ctx, network.Network{Name: "b", Prefix: pfx("10.9.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.4")}))

	// mvmd lost 10.0.0.3 while hostd was down.
	require.NoError(t, m.Reconcile(ctx, func(context.Context) ([]network.Machine, error) { return machinesAt("10.0.0.4"), nil }))
	assert.Equal(t, []network.Member{{Network: "a", Address: addr("10.0.0.4")}}, m.Members())
	tb := parseTable(t, f.table)
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.4/32"), pfx("10.8.0.0/16")}, tb.sets["net_a"], "the stale address is out of a's set")

	// The address is reused by a microVM of network b: it is a member of b only.
	require.NoError(t, m.Attach(ctx, network.Member{Network: "b", Address: addr("10.0.0.3")}))
	tb = parseTable(t, f.table)
	assert.NotContains(t, tb.sets["net_a"], pfx("10.0.0.3/32"))
	assert.Contains(t, tb.sets["net_b"], pfx("10.0.0.3/32"))

	// A pass that cannot list the machines changes nothing.
	before := len(f.calls)
	err := m.Reconcile(ctx, func(context.Context) ([]network.Machine, error) { return nil, errors.New("mvmd is down") })
	assert.ErrorContains(t, err, "mvmd is down")
	assert.Len(t, m.Members(), 2)
	assert.Len(t, f.calls, before)

	// A pass that finds every member live applies nothing.
	require.NoError(t, m.Reconcile(ctx, func(context.Context) ([]network.Machine, error) {
		return machinesAt("10.0.0.3", "10.0.0.4"), nil
	}))
	assert.Len(t, f.calls, before)
}

func TestReconciler_AHungListEndsAndBlocksNoOtherCall(t *testing.T) {
	m := newManager(&fakeRunner{}, &fakeTunnel{}, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	hung := make(chan struct{})
	r := &network.Reconciler{
		Manager: m, Timeout: 50 * time.Millisecond,
		Addresses: func(ctx context.Context) ([]network.Machine, error) {
			close(hung)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	done := make(chan error, 1)
	go func() { done <- r.Once(ctx) }()
	<-hung
	attached := make(chan error, 1)
	go func() { attached <- m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}) }()

	require.ErrorIs(t, <-done, context.DeadlineExceeded, "the pass ends when its time is up")
	select {
	case err := <-attached:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("an Attach stayed blocked behind the pass")
	}
	assert.Len(t, m.Members(), 1)
}

func TestManager_TheMeshAddressReachesTheTunnelIsReportedAndSurvivesARestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "hostd", "networks.json")
	ctx := context.Background()
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, state)
	peers := []network.Peer{{Name: "h2", PublicKey: "KEYTWO", Prefixes: []netip.Prefix{pfx("10.0.2.0/24")}, Mesh: addr("10.99.0.2")}}
	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.1"), netip.Prefix{}, peers))

	assert.Equal(t, addr("10.99.0.1"), tun.mesh, "the tunnel was given the host's mesh address")
	assert.Equal(t, peers, tun.peers, "and each peer's")
	info, ok := m.TunnelInfo()
	require.True(t, ok)
	assert.Equal(t, addr("10.99.0.1"), info.Mesh)
	assert.Equal(t, addr("10.99.0.1"), m.Mesh())

	f2, tun2 := &fakeRunner{}, &fakeTunnel{}
	again := newManager(f2, tun2, state)
	require.NoError(t, again.Load(ctx))
	assert.Equal(t, addr("10.99.0.1"), tun2.mesh, "a restarted host puts its mesh address back before the API serves")
	assert.Equal(t, peers, tun2.peers, "with each peer's")
	assert.Equal(t, addr("10.99.0.1"), again.Mesh())
}

func TestManager_AChangeOfTheMeshAddressAloneIsApplied(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	peers := []network.Peer{{PublicKey: "KEYONE", Prefixes: []netip.Prefix{pfx("10.8.2.0/24")}, Mesh: addr("10.99.0.2")}}
	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.1"), netip.Prefix{}, peers))
	sets := tun.sets

	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.1"), netip.Prefix{}, peers))
	assert.Equal(t, sets, tun.sets, "the control: the same declaration sets nothing")

	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.3"), netip.Prefix{}, peers))
	assert.Equal(t, sets+1, tun.sets, "a new mesh address is applied")
	assert.Equal(t, addr("10.99.0.3"), tun.mesh)

	moved := []network.Peer{{PublicKey: "KEYONE", Prefixes: []netip.Prefix{pfx("10.8.2.0/24")}, Mesh: addr("10.99.0.4")}}
	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.3"), netip.Prefix{}, moved))
	assert.Equal(t, sets+2, tun.sets, "a peer's new mesh address is applied")

	require.NoError(t, m.SetPeers(ctx, netip.Addr{}, netip.Prefix{}, moved))
	assert.Equal(t, sets+3, tun.sets, "and so is none")
	assert.False(t, tun.mesh.IsValid())
}

func TestRuleset_TheMeshPoolIsDroppedWholeButAProxyPeersAddress(t *testing.T) {
	c := twoNetworks()
	c.MeshPool = pfx("10.99.0.0/24")
	c.Peers = []network.Peer{
		{Name: "proxy", PublicKey: "p", Mesh: addr("10.99.0.3"), Proxy: true},
		{Name: "relay", PublicKey: "r", Mesh: addr("10.99.0.4")},
	}
	tb := parseTable(t, network.Ruleset(c))
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		{"a proxy peer to a microVM", packet{in: "wg-naru", out: "tap1", src: "10.99.0.3", dst: "10.0.0.3", dport: 8080}, true, "a proxy to a microVM"},
		{"a host behind a relay, which is no peer", packet{in: "wg-naru", out: "tap1", src: "10.99.0.77", dst: "10.0.0.3", dport: 8080}, false, "a host to a microVM"},
		{"the relay itself", packet{in: "wg-naru", out: "tap1", src: "10.99.0.4", dst: "10.0.0.3", dport: 8080}, false, "a host to a microVM"},
		{"control: a remote member of a to a local one", packet{in: "wg-naru", out: "tap1", src: "10.0.2.7", dst: "10.0.0.3"}, true, "a inside its set"},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		assert.Equal(t, tc.rule, got.rule, tc.name)
	}
	assert.NotContains(t, tb.sets, "mesh_hosts", "the pool, not the peers' addresses, is dropped")

	c.Peers = nil
	got := parseTable(t, network.Ruleset(c)).judge("forward", packet{in: "wg-naru", out: "tap1", src: "10.99.0.77", dst: "10.0.0.3"})
	assert.Equal(t, verdict{false, "a host to a microVM"}, got, "a pool with no peer still drops every host")
}

func TestManager_KeepsTheMeshPoolAcrossARestart(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "networks.json")
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, state)
	ctx := context.Background()
	require.NoError(t, m.SetPeers(ctx, addr("10.99.0.1"), pfx("10.99.0.0/24"), nil))
	assert.Equal(t, pfx("10.99.0.0/24"), m.MeshPool())

	again := newManager(&fakeRunner{}, &fakeTunnel{}, state)
	require.NoError(t, again.Load(ctx))
	assert.Equal(t, pfx("10.99.0.0/24"), again.MeshPool(), "a restarted host drops the pool before orch's next pass")
}

func TestRuleset_AMachineLeavesByTheEgressFromItsOwnAddressAndReachesNoNetwork(t *testing.T) {
	c := twoNetworks()
	c.Machines = machinesAt("10.0.0.9", "10.0.0.3")
	tb := parseTable(t, network.Ruleset(c))
	for _, tc := range []struct {
		name   string
		p      packet
		accept bool
		rule   string
	}{
		{"the Machine's own address to the egress", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "1.1.1.1"}, true, "a Machine's egress"},
		{"another address from the Machine's tap", packet{in: "tap9", out: "eth0", src: "10.0.0.77", dst: "1.1.1.1"}, false, "forged source"},
		{"the Machine to a network's member", packet{in: "tap9", out: "tap1", src: "10.0.0.9", dst: "10.0.0.3"}, false, "a Machine to a network"},
		{"the Machine to a network's remote prefix", packet{in: "tap9", out: "wg-naru", src: "10.0.0.9", dst: "10.8.2.5"}, false, "a Machine to a network"},
		{"the Machine to management", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "172.16.0.9"}, false, "a Machine to management"},
		{"the Machine to another host's Machine by the tunnel", packet{in: "tap9", out: "wg-naru", src: "10.0.0.9", dst: "10.77.4.2"}, false, "policy drop"},
		{"a network's member keeps its network's rules, though it is listed as a Machine", packet{in: "tap1", out: "eth0", src: "10.0.0.3", dst: "1.1.1.1"}, true, "a egress"},
		{"control: a network's member to the egress", packet{in: "tap2", out: "eth0", src: "10.0.0.4", dst: "1.1.1.1"}, true, "b egress"},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.accept, got.accept, tc.name)
		assert.Equal(t, tc.rule, got.rule, tc.name)
	}
	assert.False(t, tb.judge("input", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1"}).accept, "a Machine reaches no address of the host")
}

func TestRuleset_AMachineReachesNothingOnItsHost(t *testing.T) {
	c := twoNetworks()
	c.Machines = machinesAt("10.0.0.9")
	tb := parseTable(t, network.Ruleset(c))
	for _, tc := range []struct {
		name string
		p    packet
		want verdict
	}{
		{"hostd's API on the host's LAN address", packet{in: "tap9", src: "10.0.0.9", dst: "172.16.0.5", dport: 7443}, verdict{false, "microVM to the host"}},
		{"a DNS server on the tap's gateway", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1", dport: 53}, verdict{false, "microVM to the host"}},
		{"control: a network's member to hostd's API", packet{in: "tap1", src: "10.0.0.3", dst: "172.16.0.5", dport: 7443}, verdict{false, "microVM to the host"}},
		{"control: the LAN to hostd's API", packet{in: "eth0", src: "172.16.0.9", dst: "172.16.0.5", dport: 7443}, verdict{true, ""}},
	} {
		got := tb.judge("input", tc.p)
		assert.Equal(t, tc.want.accept, got.accept, tc.name)
		if !tc.want.accept {
			assert.Equal(t, tc.want.rule, got.rule, tc.name)
		}
	}
}

func TestRuleset_AMachineWithNoNetworkDeclaredLeavesByTheEgress(t *testing.T) {
	c := network.Config{Machines: machinesAt("10.0.0.9"), Management: pfx("172.16.0.0/24"), TapPrefix: "tap", Egress: "eth0"}
	tb := parseTable(t, network.Ruleset(c))
	got := tb.judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "1.1.1.1"})
	assert.True(t, got.accept, got.rule)
	got = tb.judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.8", dst: "1.1.1.1"})
	assert.Equal(t, verdict{false, "forged source"}, got, "control: another address from a tap")
	c.Egress = ""
	got = parseTable(t, network.Ruleset(c)).judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "1.1.1.1"})
	assert.Equal(t, verdict{false, "policy drop"}, got, "no egress interface, no egress")
}

func TestManager_AdmitsAMachineAndForgetsItWhenItsMicroVMIsGone(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	live := func(addrs ...string) func(context.Context) ([]network.Machine, error) {
		return func(context.Context) ([]network.Machine, error) { return machinesAt(addrs...), nil }
	}

	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.9"), addr("10.0.0.3")))
	tb := parseTable(t, f.table)
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, tb.sets["machines"], "a member's address is left to its network")
	before := len(f.calls)
	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.9")))
	assert.Len(t, f.calls, before, "admitted again, nothing changes")

	require.NoError(t, m.Reconcile(ctx, live("10.0.0.3", "10.0.0.9", "10.0.0.5")))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"],
		"a pass after the start adopts no microVM: one between its create and its Attach is a network's")
	require.NoError(t, m.Reconcile(ctx, live("10.0.0.3")))
	assert.NotContains(t, parseTable(t, f.table).sets, "machines", "a Machine whose microVM is gone leaves the set")

	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.9")))
	require.NoError(t, m.Detach(ctx, addr("10.0.0.9")))
	assert.NotContains(t, parseTable(t, f.table).sets, "machines", "a deleted Machine's microVM leaves it")
	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.9")))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.9")}))
	tb = parseTable(t, f.table)
	assert.NotContains(t, tb.sets, "machines", "an address put on a network is its network's")
	assert.Contains(t, tb.sets["net_a"], pfx("10.0.0.9/32"))
}

func TestManager_AdoptTakesTheMicroVMsOnNoNetworkAsMachines(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.Adopt(ctx, func(context.Context) ([]network.Machine, error) {
		return machinesAt("10.0.0.3", "10.0.0.9"), nil
	}))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"], "every microVM but the members")
	assert.Equal(t, []network.Member{{Network: "a", Address: addr("10.0.0.3")}}, m.Members())
}

func TestReconciler_AdoptsAtTheFirstPassThatSucceedsAndNotAfter(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	addrs, fail := machinesAt("10.0.0.9"), true
	r := &network.Reconciler{Manager: m, Timeout: time.Second, Log: slog.Default(), Addresses: func(context.Context) ([]network.Machine, error) {
		if fail {
			return nil, errors.New("mvmd is down")
		}
		return addrs, nil
	}}
	require.Error(t, r.Once(ctx))
	fail = false
	require.NoError(t, r.Once(ctx))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"], "the first pass that lists the machines adopts")
	addrs = append(addrs, machinesAt("10.0.0.5")...)
	require.NoError(t, r.Once(ctx))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"], "a later pass does not")
}

func TestManager_ANetworksMemberIsNoMachineOnceItsNetworkIsRemoved(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	ctx := context.Background()
	require.NoError(t, m.Declare(ctx, network.Network{Name: "a", Prefix: pfx("10.8.0.0/16")}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.3")}))
	require.NoError(t, m.Adopt(ctx, func(context.Context) ([]network.Machine, error) {
		return machinesAt("10.0.0.3", "10.0.0.4", "10.0.0.9"), nil
	}))
	require.NoError(t, m.Attach(ctx, network.Member{Network: "a", Address: addr("10.0.0.4")}), "adopted, then put on a")
	require.NoError(t, m.Admit(ctx, network.Limits{}, addr("10.0.0.3")), "a member admitted by mistake")
	require.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"], "the setup: the one Machine")

	require.NoError(t, m.Remove(ctx, "a"))
	assert.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, parseTable(t, f.table).sets["machines"],
		"a removed network's microVMs get no Machine's egress: they were created for a network")
}

// machinesWithForbidden is a host with two Machines on no network and the forbidden prefixes of a
// home LAN, IPv4 and IPv6, beside the management prefix.
func machinesWithForbidden() network.Config {
	return network.Config{
		Machines:   machinesAt("10.0.0.9", "10.0.0.10"),
		Management: pfx("172.16.0.0/24"), TapPrefix: "tap", Egress: "eth0",
		Forbidden: []netip.Prefix{pfx("192.168.0.0/24"), pfx("fd12:3456:789a::/48"), pfx("192.168.0.128/25")},
	}
}

func TestRuleset_MachinesWithoutForbiddenPrefixes(t *testing.T) {
	c := machinesWithForbidden()
	c.Forbidden = nil
	golden(t, "machines.nft", network.Ruleset(c))
}

func TestRuleset_MachinesWithForbiddenPrefixes(t *testing.T) {
	golden(t, "machines-forbidden.nft", network.Ruleset(machinesWithForbidden()))
}

func TestRuleset_AMachineReachesNoForbiddenPrefix(t *testing.T) {
	tb := parseTable(t, network.Ruleset(machinesWithForbidden()))
	require.Equal(t, []netip.Prefix{pfx("192.168.0.0/24")}, tb.sets["forbidden"], "the setup: the IPv4 set holds the LAN once")
	require.Equal(t, []netip.Prefix{pfx("fd12:3456:789a::/48")}, tb.sets["forbidden6"], "the setup: the IPv6 set holds the LAN's IPv6 prefix")
	for _, tc := range []struct {
		name string
		p    packet
		want verdict
	}{
		{"a Machine to the LAN's router", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "192.168.0.1"}, verdict{false, "a Machine to a forbidden prefix"}},
		{"a Machine to another LAN device", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "192.168.0.90"}, verdict{false, "a Machine to a forbidden prefix"}},
		{"the other Machine to the LAN", packet{in: "tap10", out: "eth0", src: "10.0.0.10", dst: "192.168.0.200"}, verdict{false, "a Machine to a forbidden prefix"}},
		{"a Machine to the LAN's IPv6 prefix", packet{in: "tap9", out: "eth0", src: "fd00::9", dst: "fd12:3456:789a::1"}, verdict{false, "a Machine to a forbidden prefix"}},
		{"control: the same Machine to an address outside the LAN", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "1.1.1.1"}, verdict{true, "a Machine's egress"}},
		{"control: the same Machine to the address after the LAN", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "192.168.1.1"}, verdict{true, "a Machine's egress"}},
		{"control: the management prefix keeps its own rule", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "172.16.0.9"}, verdict{false, "a Machine to management"}},
	} {
		got := tb.judge("forward", tc.p)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func machinesWithGateway() network.Config {
	c := machinesWithForbidden()
	c.Forbidden = nil
	c.Gateway = addr("10.0.0.1")
	c.GatewayUID = 6004
	return c
}

func TestRuleset_MachinesWithGateway(t *testing.T) {
	golden(t, "machines-gateway.nft", network.Ruleset(machinesWithGateway()))
}

func TestRuleset_OnlyAMachineReachesTheGatewaysPorts(t *testing.T) {
	tb := parseTable(t, network.Ruleset(machinesWithGateway()))
	require.ElementsMatch(t, []netip.Prefix{pfx("10.0.0.9/32"), pfx("10.0.0.10/32")}, tb.sets["machines"], "the setup: the Machines' set holds both")
	for _, tc := range []struct {
		name string
		p    packet
		want verdict
	}{
		{"a Machine to the gateway's port", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1", dport: 3128}, verdict{true, "a Machine to the gateway"}},
		{"the other Machine to the gateway's port", packet{in: "tap10", src: "10.0.0.10", dst: "10.0.0.1", dport: 3128}, verdict{true, "a Machine to the gateway"}},
		{"a Machine to another port of the gateway's address", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1", dport: 22}, verdict{false, "microVM to the host"}},
		{"a forged source to the gateway's port", packet{in: "tap9", src: "10.0.0.77", dst: "10.0.0.1", dport: 3128}, verdict{false, "the gateway from no Machine"}},
		{"the LAN to the gateway's port", packet{in: "eth0", src: "192.168.0.5", dst: "10.0.0.1", dport: 3128}, verdict{false, "the gateway from no Machine"}},
		{"the host itself to the gateway's port", packet{in: "lo", src: "10.0.0.1", dst: "10.0.0.1", dport: 3128}, verdict{false, "the gateway from no Machine"}},
		{"a Machine to the LLM listener's port", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1", dport: 8090}, verdict{true, "a Machine to the gateway"}},
		{"a forged source to the LLM listener's port", packet{in: "tap9", src: "10.0.0.77", dst: "10.0.0.1", dport: 8090}, verdict{false, "the gateway from no Machine"}},
		{"the LAN to the LLM listener's port", packet{in: "eth0", src: "192.168.0.5", dst: "10.0.0.1", dport: 8090}, verdict{false, "the gateway from no Machine"}},
		{"the host itself to the LLM listener's port", packet{in: "lo", src: "10.0.0.1", dst: "10.0.0.1", dport: 8090}, verdict{false, "the gateway from no Machine"}},
		{"control: the LAN to another port of the host", packet{in: "eth0", src: "192.168.0.5", dst: "10.0.0.1", dport: 22}, verdict{true, "policy accept"}},
	} {
		got := tb.judge("input", tc.p)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestRuleset_AHostWithNoGatewayAdmitsNoMachineToTheHost(t *testing.T) {
	c := machinesWithGateway()
	c.Gateway = netip.Addr{}
	got := parseTable(t, network.Ruleset(c)).judge("input", packet{in: "tap9", src: "10.0.0.9", dst: "10.0.0.1", dport: 3128})
	assert.Equal(t, verdict{false, "microVM to the host"}, got)
}

func TestRuleset_AHostWithNoForbiddenPrefixLetsAMachineReachTheLAN(t *testing.T) {
	c := machinesWithForbidden()
	c.Forbidden = nil
	tb := parseTable(t, network.Ruleset(c))
	assert.NotContains(t, tb.sets, "forbidden", "no set without the setting")
	assert.Equal(t, verdict{true, "a Machine's egress"}, tb.judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "192.168.0.1"}),
		"without the setting the LAN is what the Machine's own policy says")
}

func TestManager_KeepsTheForbiddenPrefixesForAMachineAdoptedAtStart(t *testing.T) {
	f, tun := &fakeRunner{}, &fakeTunnel{}
	m := newManager(f, tun, "")
	m.Base.Forbidden = []netip.Prefix{pfx("192.168.0.0/24")}
	require.NoError(t, m.Adopt(context.Background(), func(context.Context) ([]network.Machine, error) {
		return machinesAt("10.0.0.9"), nil
	}))
	tb := parseTable(t, f.table)
	require.Equal(t, []netip.Prefix{pfx("10.0.0.9/32")}, tb.sets["machines"], "the setup: the microVM is a Machine")
	assert.Equal(t, verdict{false, "a Machine to a forbidden prefix"}, tb.judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "192.168.0.1"}),
		"a microVM created before the setting is held by it once hostd starts with it")
	assert.Equal(t, verdict{true, "a Machine's egress"}, tb.judge("forward", packet{in: "tap9", out: "eth0", src: "10.0.0.9", dst: "1.1.1.1"}),
		"control: the same Machine still leaves for the internet")
}

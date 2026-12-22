package hostnet_test

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/garamsh/mica/daemon/internal/hostnet"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// secondDaemon is the configuration of another daemon of the node, as a node
// that runs mica-light and mica-computer has: a prefix of its own, and the name.
func secondDaemon(name string) hostnet.Config {
	c := dualStack()
	c.Name = name
	c.IPv4Prefix = netip.MustParsePrefix("10.77.1.0/24")
	c.IPv4Gateway = netip.MustParseAddr("10.77.1.1")
	c.IPv6Prefix = netip.MustParsePrefix("fd78::/64")
	c.Resolvers = []netip.Addr{netip.MustParseAddr("10.77.1.2")}
	return c
}

// tablesNamed reports which of the two tables of the name the kernel holds.
func tablesNamed(t *testing.T, name string) (netdev, inet bool) {
	t.Helper()
	c, err := nftables.New()
	require.NoError(t, err)
	tabs, err := c.ListTables()
	require.NoError(t, err)
	for _, tab := range tabs {
		if tab.Name == name {
			netdev = netdev || tab.Family == nftables.TableFamilyNetdev
			inet = inet || tab.Family == nftables.TableFamilyINet
		}
	}
	return netdev, inet
}

func TestReconcile_TwoDaemonsOfANodeEachRestartWithoutTouchingTheOthersMachines(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		policy := egressTo(5000)
		lightCfg := dualStack()
		lightCfg.Name = "mcl"
		light := newLab(t, lightCfg)
		computerCfg := secondDaemon("mcc")
		computerNet, err := hostnet.New(computerCfg)
		require.NoError(t, err)
		computer := &lab{t: t, net: computerNet, cfg: computerCfg, outside: light.outside, upMAC: light.upMAC, outsideMAC: light.outsideMAC}
		t.Cleanup(func() { _, _ = computerNet.Reconcile(context.Background(), nil) })

		a := light.start("a", policy)
		b := computer.start("b", policy)
		assert.True(t, strings.HasPrefix(a.tap, "mcld"), "mica-light's tap starts with its name: %s", a.tap)
		assert.True(t, strings.HasPrefix(b.tap, "mccd"), "mica-computer's tap starts with its name: %s", b.tap)

		// mica-computer restarts: its reconcile keeps its Machine and leaves
		// mica-light's tap and table as they are.
		lost, err := restarted(t, computer).Reconcile(context.Background(), []machine.Machine{record(b, machine.StateRunning, policy)})
		require.NoError(t, err)
		assert.Empty(t, lost)
		assert.NotNil(t, linkNamed(t, a.tap), "the other daemon's tap is not this one's to delete")
		netdev, inet := tablesNamed(t, "mcld")
		assert.True(t, netdev && inet, "nor are its tables")
		assert.True(t, a.reaches(t, a.to4(outside4, 5000), outside4, 5000), "and its Machine is still filtered by them: what its policy allows passes")
		assert.False(t, a.reaches(t, a.to4(outside4, 5001), outside4, 5001), "what it does not is dropped")

		// Then mica-light restarts, and the same holds the other way.
		lost, err = restarted(t, light).Reconcile(context.Background(), []machine.Machine{record(a, machine.StateRunning, policy)})
		require.NoError(t, err)
		assert.Empty(t, lost, "mica-light finds its Machine's tap")
		assert.NotNil(t, linkNamed(t, b.tap), "and leaves mica-computer's")
		netdev, inet = tablesNamed(t, "mccd")
		assert.True(t, netdev && inet)
		assert.True(t, b.reaches(t, b.to4(outside4, 5000), outside4, 5000))
	})
}

func TestReconcile_TakesOverTheTapsItsMachinesHadUnderTheDefaultName(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		policy := egressTo(5000)
		l := newLab(t, dualStack())
		running := l.start("running", policy)
		require.True(t, strings.HasPrefix(running.tap, "mcad"), "setup: a daemon of no name makes taps of the default name")
		// A tap of the default names whose Machine this daemon does not hold
		// is another daemon's.
		staleTap(t, "mcad0123456789a")

		named := l.cfg
		named.Name = "mcl"
		n, err := hostnet.New(named)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = n.Reconcile(context.Background(), nil) })
		lost, err := n.Reconcile(context.Background(), []machine.Machine{record(running, machine.StateRunning, policy)})
		require.NoError(t, err)
		assert.Empty(t, lost, "the Machine's tap is found under its old name")
		assert.Nil(t, linkNamed(t, running.tap), "and renamed")
		netdev, _ := chainsOfTable(t, "mcld")
		require.Len(t, netdev, 1, "the tables of the daemon's name hold the Machine's chain")
		renamed := linkNamed(t, netdev[0])
		require.NotNil(t, renamed, "the renamed tap is the one its chain is for")
		assert.NotZero(t, renamed.Attrs().Flags&1, "and it is up again")
		assert.NotNil(t, linkNamed(t, "mcad0123456789a"), "a tap it cannot tell is its own is left")
		_, inet := tablesNamed(t, "mcad")
		assert.True(t, inet, "and so are the tables of the default name while a tap of that name is left")

		// Once the other daemon has taken its taps over too, nothing uses the
		// tables of the default name, and the next reconcile deletes them.
		require.NoError(t, netlink.LinkDel(linkNamed(t, "mcad0123456789a")))
		again, err := hostnet.New(named)
		require.NoError(t, err)
		lost, err = again.Reconcile(context.Background(), []machine.Machine{record(running, machine.StateRunning, policy)})
		require.NoError(t, err)
		assert.Empty(t, lost)
		netdevLeft, inetLeft := tablesNamed(t, "mcad")
		assert.False(t, netdevLeft || inetLeft, "the tables of the default name are gone")
	})
}

func TestConfig_RefusesANetworkNameThatIsNotThreeLowercaseLetters(t *testing.T) {
	for _, name := range []string{"mv", "mcad", "MCL", "m-l", "mv1"} {
		c := dualStack()
		c.Name = name
		assert.ErrorContains(t, c.Validate(), "network name", name)
	}
	c := dualStack()
	c.Name = "mcl"
	assert.NoError(t, c.Validate())
}

// chainsOfTable lists the chains of the two tables of the name.
func chainsOfTable(t *testing.T, name string) (netdev, inet []string) {
	t.Helper()
	c, err := nftables.New()
	require.NoError(t, err)
	chains, err := c.ListChains()
	require.NoError(t, err)
	for _, ch := range chains {
		if ch.Table.Name != name {
			continue
		}
		if ch.Table.Family == nftables.TableFamilyNetdev {
			netdev = append(netdev, ch.Name)
		} else {
			inet = append(inet, ch.Name)
		}
	}
	return netdev, inet
}

package hostnet_test

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mvmd/daemon/internal/hostnet"
	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// pooled is a node of the configuration that keeps size slots.
func pooled(cfg hostnet.Config, size int) hostnet.Config {
	cfg.PoolSize = size
	return cfg
}

// newPoolLab is a lab whose adapter has filled its pool, as at the node's
// start, and stops filling it before the lab is torn down.
func newPoolLab(t *testing.T, cfg hostnet.Config) *lab {
	t.Helper()
	l := newLab(t, cfg)
	t.Cleanup(l.net.Close)
	_, err := l.net.Reconcile(context.Background(), nil)
	require.NoError(t, err)
	return l
}

// freeSlots are the slots' taps in the namespace: name to the addresses
// their alias records.
func freeSlots(t *testing.T) map[string][]netip.Addr {
	t.Helper()
	links, err := hostnet.Dump(netlink.LinkList)
	require.NoError(t, err)
	slots := make(map[string][]netip.Addr)
	for _, l := range links {
		name := l.Attrs().Name
		if l.Type() != "tuntap" || !strings.HasPrefix(name, "mvms") {
			continue
		}
		// A tap the fill is still preparing has no alias yet.
		if addrs, ok := aliasAddrs(l); ok {
			slots[name] = addrs
		}
	}
	return slots
}

func slotHolding(slots map[string][]netip.Addr, addrs []netip.Addr) (string, bool) {
	for name, held := range slots {
		if len(held) == len(addrs) && !slices.ContainsFunc(addrs, func(a netip.Addr) bool { return !slices.Contains(held, a) }) {
			return name, true
		}
	}
	return "", false
}

// endVMM lets go of the tap as the Machine's VMM does when it ends, which is
// before the lifecycle withdraws the Machine's network.
func (g *guest) endVMM() {
	g.l.t.Helper()
	require.NoError(g.l.t, g.port.f.Close())
}

func TestPool_IsFilledAtTheStartWithADownTapAndAddressesOfItsOwnPerSlot(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		newPoolLab(t, pooled(dualStack(), 3))

		slots := freeSlots(t)
		require.Len(t, slots, 3)
		seen := map[netip.Addr]bool{}
		for name, addrs := range slots {
			require.Len(t, addrs, 2, "one address per family the node serves")
			for _, a := range addrs {
				assert.False(t, seen[a], "the address %s is one slot's alone", a)
				seen[a] = true
			}
			link := linkNamed(t, name)
			assert.Zero(t, link.Attrs().RawFlags&unix.IFF_UP, "a free slot's link stays down")
		}
		_, inet := chainsOf(t)
		assert.Contains(t, inet, "forward", "the tables are made with the pool")
	})
}

func TestPool_AMachineTakesASlotAndThePoolIsFilledAgain(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newPoolLab(t, pooled(dualStack(), 2))
		before := freeSlots(t)

		w := watchLinks(t)
		g := l.start("m", egressTo(5000))
		slotTap, ok := slotHolding(before, g.identity.Addresses)
		require.True(t, ok, "the Machine's addresses %v are a slot's", g.identity.Addresses)
		w.settle(t)

		link := linkNamed(t, g.tap)
		require.NotNil(t, link)
		moved, ok := aliasAddrs(link)
		require.True(t, ok, "the Machine's tap is the slot's device, its alias with it")
		assert.Equal(t, before[slotTap], moved)
		tap := link.(*netlink.Tuntap)
		assert.Equal(t, vmmUser.UID, tap.Owner, "the slot's tap is given to the Machine's VMM user")
		assert.Equal(t, vmmUser.GID, tap.Group)
		up, chainsThen := w.wasUp(g.tap)
		require.True(t, up)
		assert.Contains(t, chainsThen, g.tap, "the rules were committed before the link came up")
		assert.True(t, g.reaches(t, g.to4(outside4, 5000), outside4, 5000), "the Machine's traffic passes as its policy allows")
		assert.False(t, g.reaches(t, g.to4(outside4, 6000), outside4, 6000), "and nothing else")

		require.True(t, eventually(func() bool { return len(freeSlots(t)) == 2 }), "the pool is filled again")
		for name, addrs := range freeSlots(t) {
			assert.NotEqual(t, slotTap, name)
			for _, a := range addrs {
				assert.NotContains(t, g.identity.Addresses, a, "no free slot holds the Machine's addresses")
			}
		}
	})
}

// aliasAddrs reads the slot addresses a tap's alias records.
func aliasAddrs(link netlink.Link) ([]netip.Addr, bool) {
	fields := strings.Fields(link.Attrs().Alias)
	if len(fields) < 2 || fields[0] != "mvmd-slot" {
		return nil, false
	}
	var addrs []netip.Addr
	for _, f := range fields[1:] {
		addrs = append(addrs, netip.MustParseAddr(f))
	}
	return addrs, true
}

func TestPool_AReleasedSlotLosesItsRulesAndIsTakenAgainFirst(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newPoolLab(t, pooled(dualStack(), 1))
		ctx := context.Background()

		first := l.start("first", egressTo(5000))
		index := first.linkIndex
		require.True(t, eventually(func() bool { return len(freeSlots(t)) == 1 }), "the pool is filled again")

		first.endVMM()
		require.NoError(t, l.net.Release(ctx, first.id))
		assert.Empty(t, leftovers(t, first.tap), "the Machine's tap, chains and rules are gone")
		slots := freeSlots(t)
		require.Len(t, slots, 1, "a full pool keeps the returned slot and lets go of another")
		name, ok := slotHolding(slots, first.identity.Addresses)
		require.True(t, ok, "the returned slot keeps its addresses")
		link := linkNamed(t, name)
		assert.Equal(t, index, link.Attrs().Index, "it is the same device")
		assert.Zero(t, link.Attrs().RawFlags&unix.IFF_UP, "with its link down")
		assert.Equal(t, uint32(0), link.(*netlink.Tuntap).Owner, "and no VMM user's")
		routes, err := hostnet.Dump(func() ([]netlink.Route, error) { return netlink.RouteList(link, netlink.FAMILY_ALL) })
		require.NoError(t, err)
		for _, r := range routes {
			assert.Equal(t, unix.RTPROT_KERNEL, int(r.Protocol), "no route of the Machine's is left: %s", r.Dst)
		}

		second := l.start("second", egressTo(6000))
		assert.ElementsMatch(t, first.identity.Addresses, second.identity.Addresses, "the next Machine takes the returned slot")
		assert.Equal(t, index, second.linkIndex)
		assert.True(t, second.reaches(t, second.to4(outside4, 6000), outside4, 6000), "under its own policy")
		assert.False(t, second.reaches(t, second.to4(outside4, 5000), outside4, 5000), "not the one before it")
	})
}

func TestPool_AWithdrawnMachineKeepsItsSlotAndTakesItBackAtTheNextApply(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newPoolLab(t, pooled(dualStack(), 1))
		ctx := context.Background()
		g := l.start("m", egressTo(5000))
		require.True(t, eventually(func() bool { return len(freeSlots(t)) == 1 }))

		g.endVMM()
		require.NoError(t, l.net.Withdraw(ctx, g.id))
		assert.Empty(t, leftovers(t, g.tap))
		require.Len(t, freeSlots(t), 2, "the slot's tap waits under a slot name")
		other, err := l.net.Allocate(ctx, "other", machine.Want{})
		require.NoError(t, err)
		assert.NotElementsMatch(t, g.identity.Addresses, other.Addresses, "a withdrawn Machine's slot is not given to another")

		tap, err := l.net.Apply(ctx, g.id, vmmUser, egressTo(5000))
		require.NoError(t, err)
		assert.Equal(t, g.linkIndex, linkNamed(t, tap).Attrs().Index, "the next Apply takes the same device")
	})
}

func TestPool_AnAddressAMachineAsksForIsTakenFromTheSlotThatHeldIt(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newPoolLab(t, pooled(dualStack(), 2))
		var asked netip.Addr
		for _, addrs := range freeSlots(t) {
			asked = addrs[0]
			break
		}
		identity, err := l.net.Allocate(context.Background(), "m", machine.Want{Addresses: []netip.Addr{asked}})
		require.NoError(t, err)
		assert.Contains(t, identity.Addresses, asked)
		require.True(t, eventually(func() bool {
			slots := freeSlots(t)
			for _, addrs := range slots {
				if slices.Contains(addrs, asked) {
					return false
				}
			}
			return len(slots) == 2
		}), "the slot that held it is gone and another takes its place")
	})
}

func TestPool_ARestartFindsTheSlotsAgainFromTheKernelAndTheRecords(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newPoolLab(t, pooled(dualStack(), 2))
		ctx := context.Background()
		policy := egressTo(5000)
		running := l.start("running", policy)
		stopped := l.start("stopped", policy)
		require.True(t, eventually(func() bool { return len(freeSlots(t)) == 2 }))
		free := freeSlots(t)
		stopped.endVMM()
		l.net.Close()

		n, err := hostnet.New(l.cfg)
		require.NoError(t, err)
		t.Cleanup(n.Close)
		lost, err := n.Reconcile(ctx, []machine.Machine{record(running, machine.StateRunning, policy), record(stopped, machine.StateStopped, policy)})
		require.NoError(t, err)
		assert.Empty(t, lost)

		assert.NotNil(t, linkNamed(t, running.tap), "the running Machine keeps its tap")
		assert.True(t, running.reaches(t, running.to4(outside4, 5000), outside4, 5000))
		assert.Nil(t, linkNamed(t, stopped.tap), "the stopped Machine's tap is gone")
		slots := freeSlots(t)
		_, ok := slotHolding(slots, stopped.identity.Addresses)
		assert.True(t, ok, "and back under a slot name, still the stopped Machine's")
		for name, addrs := range free {
			assert.Equal(t, addrs, slots[name], "the free slots are kept")
		}

		other, err := n.Allocate(ctx, "other", machine.Want{})
		require.NoError(t, err)
		assert.NotElementsMatch(t, stopped.identity.Addresses, other.Addresses, "a slot a record holds is not given to another")
		tap, err := n.Apply(ctx, stopped.id, vmmUser, policy)
		require.NoError(t, err)
		assert.Equal(t, stopped.linkIndex, linkNamed(t, tap).Attrs().Index, "the stopped Machine takes its slot's device again")
	})
}

func TestConfig_RefusesAPoolTheAddressesCannotHold(t *testing.T) {
	cfg := dualStack()
	cfg.IPv4Prefix = netip.MustParsePrefix("10.77.0.0/29")
	cfg.PoolSize = int(cfg.MachineAddresses()) + 1
	assert.Error(t, cfg.Validate())
	cfg.PoolSize = int(cfg.MachineAddresses())
	assert.NoError(t, cfg.Validate())
	cfg.PoolSize = -1
	assert.Error(t, cfg.Validate())
}

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeDoors holds doors, the doors whose sockets were opened to their
// containers, and why one's cannot be.
type fakeDoors struct {
	doors    []Door
	unlocked map[string]bool
	locked   map[string]error
}

func (f *fakeDoors) Doors() []Door { return f.doors }

func (f *fakeDoors) Unlock(id string) error {
	if err := f.locked[id]; err != nil {
		return err
	}
	if f.unlocked == nil {
		f.unlocked = map[string]bool{}
	}
	f.unlocked[id] = true
	return nil
}

func testDoor(id, policy string) Door {
	return Door{ID: id, Namespace: "team-a", Policy: policy, Socket: "/run/sluice/doors/" + id + "/gateway.sock"}
}

func TestEgress_PutsADoorInTheTableWithItsPolicysDestinations(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	e.opts.Internal = []string{"one.svc:8080", "two.svc:8080"}
	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com:443", "one.svc:8080"}})
	policies.items = setPolicy(policies.items, "team-b", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"other.example.com"}})
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "web")}}
	e.SetDoors(doors)

	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Equal(t, egressapi.Workspace{ID: "c-1", Socket: "/run/sluice/doors/c-1/gateway.sock",
		Hosts: []string{"example.com:443", "one.svc:8080"}, Internal: []string{"one.svc:8080"}}, doorOf(t, gw, "c-1"))
	assert.True(t, doors.unlocked["c-1"])
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-2"), "not in the gateway's table")

	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{})
	require.NoError(t, e.Sync(t.Context()))
	assert.Empty(t, doorOf(t, gw, "c-1").Hosts, "a policy's change reaches an open door")

	doors.doors = nil
	require.NoError(t, e.Sync(t.Context()))
	for _, w := range gw.held.Workspaces {
		assert.NotEqual(t, "c-1", w.ID)
	}
}

func TestEgress_ADoorOfAMissingPolicyReachesNothing(t *testing.T) {
	e, gw, _, _ := newEgress(t, "")
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "none")}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	w := doorOf(t, gw, "c-1")
	assert.Empty(t, w.Hosts)
	assert.False(t, w.Internet)
}

func TestEgress_ADoorWaitsForAPolicyItsSocketDoesNotCarryYet(t *testing.T) {
	e, _, policies, _ := newEgress(t, "")
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "web")}})
	for name, spec := range map[string]workspaceapi.EgressPolicySpec{
		"connections": {Connections: []workspaceapi.EgressConnection{{}}},
		"routes":      {Routes: []string{"provider"}},
	} {
		t.Run(name, func(t *testing.T) {
			policies.items = setPolicy(policies.items, "team-a", "web", spec)
			assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-1"), "names connections or routes")
		})
	}
}

func TestEgress_ADoorTheGatewayWouldRefuseKeepsNoOtherOut(t *testing.T) {
	e, gw, _, _ := newEgress(t, "")
	e.SetDoors(&fakeDoors{doors: []Door{
		testDoor("Not a label", "web"),
		testDoor("c-2", "web"),
	}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-2"))
	doorOf(t, gw, "c-2")
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "Not a label"), "would refuse the door")
}

func TestEgress_ServeDoorWaitsItsTurnNoLongerThanItsContext(t *testing.T) {
	e, _, _, _ := newEgress(t, "")
	done, err := e.takeTurn(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, e.ServeDoor(ctx, "c-1"), context.DeadlineExceeded)
	done()
}

func TestEgress_ADoorPastItsShareOfTheTableLosesItsRightsAlone(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "web")
	long := func(n int) (hosts []string) {
		for i := range n {
			hosts = append(hosts, fmt.Sprintf("h%03d.%s.%s.%s.example:65535", i, strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63)))
		}
		return hosts
	}
	doors := &fakeDoors{}
	for i := range MaxDoors {
		doors.doors = append(doors.doors, testDoor(fmt.Sprintf("c-%03d", i), "largest"))
	}
	e.SetDoors(doors)
	policies.items = setPolicy(policies.items, "team-a", "largest", workspaceapi.EgressPolicySpec{Hosts: long(egressapi.MaxHosts)})
	require.NoError(t, e.ServeDoor(t.Context(), "c-000"), "the largest policy fits in the share")
	require.NoError(t, e.ServeDoor(t.Context(), fmt.Sprintf("c-%03d", MaxDoors-1)))
	table, err := json.Marshal(gw.held)
	require.NoError(t, err)
	assert.Greater(t, len(table), maxDoorsTable/2, "the setup: the doors are large")
	assert.Less(t, len(table), maxTable)

	// Each host is in the table twice where it is internal too.
	doors.doors[0].Policy = "twice"
	policies.items = setPolicy(policies.items, "team-a", "twice", workspaceapi.EgressPolicySpec{Hosts: long(egressapi.MaxHosts)})
	e.opts.Internal = long(egressapi.MaxHosts)
	policies.items = setPolicy(policies.items, "team-a", "largest", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com"}})
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-000"), "bytes of the gateway's table, and a door may take")
	assert.Empty(t, doorOf(t, gw, "c-000").Hosts, "what it had is taken back")
	require.NoError(t, e.ServeDoor(t.Context(), "c-001"))
	assert.Equal(t, []string{"example.com"}, doorOf(t, gw, "c-001").Hosts, "another door's change is taken")
	assert.NotEmpty(t, doorOf(t, gw, "uid-1").Hosts, "the VM has its rights")
}

func TestEgress_DoorsAreLeftOutWhereTheOthersFillTheTable(t *testing.T) {
	e, _, _, _ := newEgress(t, "")
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "web")}})
	for _, c := range []struct {
		others, doors int
		unserved      bool
	}{{0, 1, false}, {maxTable - 1000*MaxDoors, 1, false}, {maxTable - 100, 0, true}} {
		table := egressapi.Table{Listen: egressListen, Workspaces: []egressapi.Workspace{}}
		table.Instance = strings.Repeat("x", c.others)
		require.NoError(t, e.addDoors(&table, nil))
		assert.Len(t, table.Workspaces, c.doors)
		assert.Equal(t, c.unserved, e.unserved["c-1"] != nil)
	}
}

func TestEgress_ASocketThatIsGoneIsMadeAnew(t *testing.T) {
	e, gw, _, _ := newEgress(t, "web")
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "web"), testDoor("c-2", "web")}}
	e.SetDoors(doors)
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	var tables [][]string
	gw.took = func(table egressapi.Table) {
		var ids []string
		for _, w := range table.Workspaces {
			ids = append(ids, w.ID)
		}
		if tables = append(tables, ids); !slices.Contains(ids, "c-1") {
			delete(doors.locked, "c-1")
		}
	}
	doors.locked = map[string]error{"c-1": fs.ErrNotExist}
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Equal(t, [][]string{{"uid-1", "c-2"}, {"uid-1", "c-1", "c-2"}}, tables)

	tables = nil
	doors.locked = map[string]error{"c-1": errors.New("no socket")}
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-1"), "no socket")
	require.NoError(t, e.ServeDoor(t.Context(), "c-2"))
	assert.Empty(t, tables, "what is there and is no socket is not made anew")
	doors.locked = nil
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"), "it is tried again with the table the same")
}

func TestEgress_AHangingGatewayHoldsAPassUpForATimeAlone(t *testing.T) {
	e, gw, _, _ := newEgress(t, "")
	require.NoError(t, e.Sync(context.Background()))
	assert.True(t, gw.bounded)
}

// setPolicy answers items with spec as the policy namespace/name.
func setPolicy(items []workspaceapi.EgressPolicy, namespace, name string, spec workspaceapi.EgressPolicySpec) []workspaceapi.EgressPolicy {
	items = slices.DeleteFunc(items, func(p workspaceapi.EgressPolicy) bool { return p.Namespace == namespace && p.Name == name })
	p := egressPolicy(namespace, name, "1")
	p.Spec = spec
	return append(items, p)
}

func doorOf(t *testing.T, gw *fakeGateway, id string) egressapi.Workspace {
	t.Helper()
	for _, w := range gw.held.Workspaces {
		if w.ID == id {
			return w
		}
	}
	require.Failf(t, "not in the table", "%s", id)
	return egressapi.Workspace{}
}

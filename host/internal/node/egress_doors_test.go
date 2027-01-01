package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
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
	trusted  map[string]string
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

func (f *fakeDoors) Trust(id, certificate string) error {
	if f.trusted == nil {
		f.trusted = map[string]string{}
	}
	if f.trusted[id] = certificate; certificate == "" {
		delete(f.trusted, id)
	}
	return nil
}

// testDoor is the door of id, of a container of its own of the namespace team-a,
// with the policy given.
func testDoor(id, policy string) Door {
	return Door{
		ID: id, Policy: policy, Container: egressapi.Container{PodUID: "uid-of-" + id, Name: "app", Namespace: "team-a", Pod: "pod-of-" + id},
		Socket: "/run/sluice/doors/" + id + "/gateway.sock", LLMSocket: "/run/sluice/doors/" + id + "/llm.sock",
	}
}

func TestEgress_PutsADoorInTheTableWithItsPolicysDestinations(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	e.opts.Internal = []string{"one.svc:8080", "two.svc:8080"}
	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com:443", "one.svc:8080"}})
	policies.items = setPolicy(policies.items, "team-b", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"other.example.com"}})
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "web")}}
	e.SetDoors(doors)

	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Equal(t, egressapi.Workspace{ID: "c-1", Socket: "/run/sluice/doors/c-1/gateway.sock", LLMSocket: "/run/sluice/doors/c-1/llm.sock",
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

var appConnection = workspaceapi.EgressConnection{Name: "app", Hosts: []string{"api.example.com"}}

func TestEgress_ADoorsConnectionWaitsForAGatewayThatKnowsContainers(t *testing.T) {
	for version, knows := range map[string]bool{
		"": false, "not a release": false, "v0.1.0-dev.9": false, "v0.1.0-dev.15": false,
		"v0.1.0-dev.16": true, "v0.1.0-dev.100": true, "v0.1.0": true, "v1.2.3": true,
	} {
		t.Run(version, func(t *testing.T) {
			e, gw, policies, _ := newEgress(t, "web")
			policies.items = setPolicy(policies.items, "team-a", "app", workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection}})
			e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "app"), testDoor("c-2", "web")}})
			gw.version = version

			err := e.ServeDoor(t.Context(), "c-1")
			w := doorOf(t, gw, "c-1")
			require.NoError(t, e.ServeDoor(t.Context(), "c-2"), "a policy without connections waits for no release")
			assert.Equal(t, []string{"example.org", "*.github.com", "example.org:80"}, doorOf(t, gw, "uid-1").Hosts, "a VM's rights are as ever")
			assert.Nil(t, doorOf(t, gw, "uid-1").Container)
			if !knows {
				assert.ErrorContains(t, err, "names connections, which the gateway on this node gives a container from release v0.1.0-dev.16")
				assert.Nil(t, w.Container, "such a gateway refuses the whole table for it")
				assert.Empty(t, w.Bindings)
				assert.Empty(t, gw.held.Secrets)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, &egressapi.Container{PodUID: "uid-of-c-1", Name: "app", Namespace: "team-a", Pod: "pod-of-c-1"}, w.Container)
			assert.Nil(t, w.Sandbox)
			assert.Empty(t, w.Principal)
			assert.Equal(t, []string{"api.example.com"}, w.Hosts)
			require.Len(t, gw.held.Secrets, 1)
			secret := gw.held.Secrets[0]
			assert.Equal(t, "app", secret.Connection)
			assert.Equal(t, []egressapi.Binding{{Placeholder: "{sandbox-route:app}", Secret: secret.SecretRef}}, w.Bindings)
		})
	}
}

func TestEgress_ADoorFollowsTheGatewaysRelease(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	policies.items = setPolicy(policies.items, "team-a", "app", workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection}})
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "app")}})
	gw.version = "v0.1.0-dev.15"
	require.Error(t, e.ServeDoor(t.Context(), "c-1"))
	gw.lost()
	gw.version = "v0.1.0-dev.16"
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.NotNil(t, doorOf(t, gw, "c-1").Container)
	gw.lost()
	gw.version = "v0.1.0-dev.15"
	require.NoError(t, e.Sync(t.Context()))
	assert.Nil(t, doorOf(t, gw, "c-1").Container)
}

func TestEgress_ADoorHasTheModelAPIsOfItsPolicyWithAnyGateway(t *testing.T) {
	e, gw, policies, _ := newEgressWith(t, "", providerFixture(), testLog())
	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{Routes: []string{"anthropic"}})
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "web")}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	allowed, ok := gw.opened.LookupSocket("/run/sluice/doors/c-1/gateway.sock")
	require.True(t, ok)
	require.Len(t, allowed.LLM, 1)
	assert.Equal(t, "{sandbox-route:anthropic}", allowed.LLM[0].Placeholder)
	assert.Equal(t, "/run/sluice/doors/c-1/llm.sock", allowed.LLMSocket)
}

func TestEgress_ADoorIsServedOnceItHoldsTheCertificateOfItsCA(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	gw.version = containersSince
	policies.items = setPolicy(policies.items, "team-a", "app", workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection}})
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "app"), testDoor("c-2", "web")}}
	e.SetDoors(doors)
	gw.authorities = map[string]string{"c-1": "first"}
	gw.away = errors.New("the gateway went away")
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-1"), "the gateway went away")
	assert.Empty(t, doors.trusted)

	gw.away = nil
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	require.NoError(t, e.ServeDoor(t.Context(), "c-2"))
	assert.Equal(t, map[string]string{"c-1": "first"}, doors.trusted, "the gateway made no CA for the other")
	assert.Equal(t, 1, gw.sets, "the table is the same")

	// A gateway that lost its state makes another CA.
	gw.lost()
	gw.authorities["c-1"] = "second"
	require.NoError(t, e.Sync(t.Context()))
	assert.Equal(t, "second", doors.trusted["c-1"])

	// The gateway keeps the CA of a door whose policy names no connection any more.
	policies.items = setPolicy(policies.items, "team-a", "app", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com"}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Empty(t, doors.trusted)
}

func TestEgress_AnOpenDoorThatTheGatewayWouldRefuseKeepsItsPlaceWithNoRight(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	gw.version = containersSince
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "web")}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	require.NotEmpty(t, doorOf(t, gw, "c-1").Hosts, "the setup")
	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection, {Name: "app", Hosts: []string{"other.example.com"}}}})
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-1"), "would refuse the door")
	assert.Empty(t, doorOf(t, gw, "c-1").Hosts)
}

func TestEgress_ADoorThatLosesItsRightsIsLoggedOnceForEachReason(t *testing.T) {
	var logged bytes.Buffer
	e, gw, policies, _ := newEgressWith(t, "", nil, slog.New(slog.NewTextHandler(&logged, nil)))
	gw.version = containersSince
	e.SetDoors(&fakeDoors{doors: []Door{testDoor("c-1", "web")}})
	lost := func(spec workspaceapi.EgressPolicySpec) int {
		logged.Reset()
		policies.items = setPolicy(policies.items, "team-a", "web", spec)
		for range 3 {
			require.NoError(t, e.Sync(t.Context()))
		}
		return strings.Count(logged.String(), "it is given no right\" id=c-1 ")
	}
	twice := workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection, {Name: "app", Hosts: []string{"other.example.com"}}}}
	// Each host is in the table twice where it is internal too.
	large := workspaceapi.EgressPolicySpec{Hosts: longHosts()}
	e.opts.Internal = large.Hosts
	assert.Zero(t, lost(workspaceapi.EgressPolicySpec{Hosts: []string{"example.com"}}))
	assert.Equal(t, 1, lost(twice), "the gateway would refuse its policy")
	assert.Equal(t, 1, lost(large), "it is past its share")
	assert.Contains(t, logged.String(), "bytes of the gateway's table")
	assert.Zero(t, lost(workspaceapi.EgressPolicySpec{Hosts: []string{"example.com"}}))
	assert.Equal(t, 1, lost(twice), "it is lost again")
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
	doors := &fakeDoors{}
	for i := range MaxDoors {
		doors.doors = append(doors.doors, testDoor(fmt.Sprintf("c-%03d", i), "largest"))
	}
	e.SetDoors(doors)
	policies.items = setPolicy(policies.items, "team-a", "largest", workspaceapi.EgressPolicySpec{Hosts: longHosts()})
	require.NoError(t, e.ServeDoor(t.Context(), "c-000"), "the largest policy fits in the share")
	require.NoError(t, e.ServeDoor(t.Context(), fmt.Sprintf("c-%03d", MaxDoors-1)))
	table, err := json.Marshal(gw.held)
	require.NoError(t, err)
	assert.Greater(t, len(table), maxDoorsTable/2, "the setup: the doors are large")
	assert.Less(t, len(table), maxTable)

	// Each host is in the table twice where it is internal too.
	doors.doors[0].Policy = "twice"
	policies.items = setPolicy(policies.items, "team-a", "twice", workspaceapi.EgressPolicySpec{Hosts: longHosts()})
	e.opts.Internal = longHosts()
	policies.items = setPolicy(policies.items, "team-a", "largest", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com"}})
	assert.ErrorContains(t, e.ServeDoor(t.Context(), "c-000"), "bytes of the gateway's table, and it may take")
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
		table := draft{bound: map[string]bool{}, connected: map[string]egressapi.Secret{},
			Table: egressapi.Table{Listen: egressListen, Workspaces: []egressapi.Workspace{}, Instance: strings.Repeat("x", c.others)}}
		_, err := e.addDoors(&table, nil, true)
		require.NoError(t, err)
		assert.Len(t, table.Workspaces, c.doors)
		assert.Equal(t, c.unserved, e.unserved["c-1"] != nil)
	}
}

func TestEgress_ASocketThatIsGoneIsMadeAnew(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "web")
	gw.version = containersSince
	policies.items = setPolicy(policies.items, "team-a", "app", workspaceapi.EgressPolicySpec{Connections: []workspaceapi.EgressConnection{appConnection}})
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "app"), testDoor("c-2", "web")}}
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
	gw.authorities = map[string]string{"c-1": "made anew"}
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Equal(t, "made anew", doors.trusted["c-1"])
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

// longHosts are as many hosts as a policy has at most, of the longest names.
func longHosts() (hosts []string) {
	for i := range egressapi.MaxHosts {
		hosts = append(hosts, fmt.Sprintf("h%03d.%s.%s.%s.example:65535", i, strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63)))
	}
	return hosts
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

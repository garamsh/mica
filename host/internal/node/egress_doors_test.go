package node

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeDoors holds doors and counts how often their sockets were opened to
// their containers.
type fakeDoors struct {
	doors    []Door
	unlocked int
	trusted  map[string]string
}

func (f *fakeDoors) Doors() []Door { return f.doors }
func (f *fakeDoors) Unlock()       { f.unlocked++ }

func (f *fakeDoors) Trust(id, certificate string) error {
	if f.trusted == nil {
		f.trusted = map[string]string{}
	}
	f.trusted[id] = certificate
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
	assert.Positive(t, doors.unlocked)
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
	e, gw, _, _ := newEgress(t, "")
	doors := &fakeDoors{doors: []Door{testDoor("c-1", "web"), testDoor("c-2", "web")}}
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

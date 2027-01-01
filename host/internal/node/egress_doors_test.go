package node

import (
	"context"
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
}

func (f *fakeDoors) Doors() []Door { return f.doors }
func (f *fakeDoors) Unlock()       { f.unlocked++ }

func TestEgress_PutsADoorInTheTableWithItsPolicysDestinations(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "")
	e.opts.Internal = []string{"one.svc:8080", "two.svc:8080"}
	policies.items = setPolicy(policies.items, "team-a", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"example.com:443", "one.svc:8080"}})
	policies.items = setPolicy(policies.items, "team-b", "web", workspaceapi.EgressPolicySpec{Hosts: []string{"other.example.com"}})
	doors := &fakeDoors{doors: []Door{{ID: "c-1", Namespace: "team-a", Policy: "web", Socket: "/run/sluice/doors/c-1/gateway.sock"}}}
	e.SetDoors(doors)

	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	assert.Equal(t, egressapi.Workspace{ID: "c-1", Socket: "/run/sluice/doors/c-1/gateway.sock",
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
	e.SetDoors(&fakeDoors{doors: []Door{{ID: "c-1", Namespace: "team-a", Policy: "none", Socket: "/run/sluice/doors/c-1/gateway.sock"}}})
	require.NoError(t, e.ServeDoor(t.Context(), "c-1"))
	w := doorOf(t, gw, "c-1")
	assert.Empty(t, w.Hosts)
	assert.False(t, w.Internet)
}

func TestEgress_ADoorWaitsForAPolicyItsSocketDoesNotCarryYet(t *testing.T) {
	e, _, policies, _ := newEgress(t, "")
	e.SetDoors(&fakeDoors{doors: []Door{{ID: "c-1", Namespace: "team-a", Policy: "web", Socket: "/run/sluice/doors/c-1/gateway.sock"}}})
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
		{ID: "Not a label", Namespace: "team-a", Policy: "web", Socket: "/run/sluice/doors/x/gateway.sock"},
		{ID: "c-2", Namespace: "team-a", Policy: "web", Socket: "/run/sluice/doors/c-2/gateway.sock"},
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

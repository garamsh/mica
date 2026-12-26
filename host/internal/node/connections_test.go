package node

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// forge is a connection of the policies of these tests.
func forge(hosts ...string) workspaceapi.EgressConnection {
	return workspaceapi.EgressConnection{Name: "forge", Hosts: hosts}
}

// syncPolicy sets the table of a VM whose Sandbox has a principal, under the policy web of
// team-a as change makes it.
func syncPolicy(t *testing.T, change func(*Egress, *workspaceapi.EgressPolicySpec)) egressapi.Table {
	t.Helper()
	e, gw, _ := newIdentityEgress(t, "p")
	change(e, &e.policies.(*fakePolicies).items[0].Spec)
	require.NoError(t, e.sync(t.Context()))
	return gw.table(t)
}

func TestEgress_GivesTheGatewayTheMachinePrefixesAsTheWorkspacesAndTheInstallationsRangesAsForbidden(t *testing.T) {
	table := syncPolicy(t, func(*Egress, *workspaceapi.EgressPolicySpec) {})
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("fd77::/64")}, table.WorkspacePrefixes)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}, table.Forbidden)
}

func TestEgress_GivesTheInternetOnlyToAPolicyThatAsksOnANodeThatNamesItsOwnRanges(t *testing.T) {
	asks := func(_ *Egress, s *workspaceapi.EgressPolicySpec) { s.Internet = true }
	assert.True(t, syncPolicy(t, asks).Workspaces[0].Internet, "control")
	assert.False(t, syncPolicy(t, func(*Egress, *workspaceapi.EgressPolicySpec) {}).Workspaces[0].Internet, "a policy that does not ask")
	assert.False(t, syncPolicy(t, func(e *Egress, s *workspaceapi.EgressPolicySpec) {
		s.Internet = true
		e.opts.Forbidden = nil
	}).Workspaces[0].Internet, "an installation that names no range of its own")
}

// An internal destination is the workspace's only where the installation lists it and the
// policy's own hosts name the same name and port.
func TestEgress_GivesAWorkspaceTheListedInternalDestinationsItsHostsName(t *testing.T) {
	table := syncPolicy(t, func(e *Egress, s *workspaceapi.EgressPolicySpec) {
		e.opts.Internal = []string{
			"api.corp.test:443", "git.corp.test:22", "other-port.corp.test:8443", "below.corp.test:443",
			"connected.corp.test:443", "unnamed.corp.test:443",
		}
		s.Hosts = []string{"api.corp.test", "git.corp.test:22", "other-port.corp.test", "*.corp.test", "unlisted.corp.test"}
		s.Internet = true
		s.Connections = []workspaceapi.EgressConnection{forge("connected.corp.test")}
	})
	assert.Equal(t, []string{"api.corp.test:443", "git.corp.test:22"}, table.Workspaces[0].Internal)
}

func TestEgress_BindsAPolicysConnectionForItsHostsAndPathAndReachesThem(t *testing.T) {
	table := syncPolicy(t, func(_ *Egress, s *workspaceapi.EgressPolicySpec) {
		c := forge("forge.test", "example.org")
		c.PathPrefix = "/repos/org/"
		s.Connections = []workspaceapi.EgressConnection{c}
	})
	w := table.Workspaces[0]
	assert.Equal(t, []string{"example.org", "*.github.com", "example.org:80", "forge.test"}, w.Hosts)
	require.Len(t, w.Bindings, 1)
	assert.Equal(t, "{sandbox-route:forge}", w.Bindings[0].Placeholder)
	require.Len(t, table.Secrets, 1)
	s := table.Secrets[0]
	assert.Equal(t, w.Bindings[0].Secret, s.SecretRef)
	assert.Equal(t, egressapi.ProviderBroker, s.Provider)
	assert.Equal(t, "forge", s.Connection)
	assert.Equal(t, []string{"forge.test", "example.org"}, s.Hosts, "the connection's hosts alone")
	assert.Equal(t, "/repos/org/", s.PathPrefix)
}

func TestEgress_BindsNoConnectionWithoutASandboxAndPrincipalButReachesItsHosts(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "web")
	policies.items[0].Spec.Connections = []workspaceapi.EgressConnection{forge("forge.test")}
	require.NoError(t, e.sync(t.Context()))
	w := gw.table(t).Workspaces[0]
	assert.Empty(t, w.Bindings)
	assert.Contains(t, w.Hosts, "forge.test")
}

func TestEgress_PutsNothingInForANameThatIsBothARouteAndAConnection(t *testing.T) {
	providers := providerFixture()
	e, gw, policies := newProviderEgress(t, providers, testLog())
	identified, _, sandboxes := newIdentityEgress(t, "p")
	e.sandboxes, e.pods = sandboxes, identified.pods
	pods := e.pods.(*fakePods)
	pod := pods.pods["team-a/ws-1"]
	pod.Annotations = map[string]string{workspaceapi.AnnotationEgressPolicy: "web"}
	pods.pods["team-a/ws-1"] = pod
	spec := &policies.items[0].Spec
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Workspaces[0].Bindings, 2, "control: both providers are bound")

	spec.Connections = []workspaceapi.EgressConnection{{Name: "openai", Hosts: []string{"forge.test"}}}
	require.NoError(t, e.sync(t.Context()))
	w := gw.table(t).Workspaces[0]
	require.Len(t, w.Bindings, 1)
	assert.Equal(t, "{sandbox-route:anthropic}", w.Bindings[0].Placeholder)
}

// Two policies may declare one connection's name with different hosts: each workspace's binding
// is to its own policy's declaration.
func TestConnectionSecret_IsSharedOnlyByDeclarationsThatAreAlike(t *testing.T) {
	a, err := connectionSecret(forge("a.test"))
	require.NoError(t, err)
	alike, err := connectionSecret(forge("a.test"))
	require.NoError(t, err)
	assert.Equal(t, a.SecretRef, alike.SecretRef)
	other, err := connectionSecret(forge("b.test"))
	require.NoError(t, err)
	assert.NotEqual(t, a.SecretRef, other.SecretRef, "other hosts")
	narrowed := forge("a.test")
	narrowed.PathPrefix = "/x/"
	n, err := connectionSecret(narrowed)
	require.NoError(t, err)
	assert.NotEqual(t, a.SecretRef, n.SecretRef, "another path prefix")
}

// The gateway refuses a table past its bounds whole, which would leave every workspace of the
// node on the old table.
func TestEgress_LeavesOutAConnectionPastTheGatewaysBoundsAndSetsTheTable(t *testing.T) {
	table := syncPolicy(t, func(_ *Egress, s *workspaceapi.EgressPolicySpec) {
		for i := range egressapi.MaxBindings + 1 {
			s.Connections = append(s.Connections, workspaceapi.EgressConnection{Name: fmt.Sprintf("c%d", i), Hosts: []string{"a.test"}})
		}
		s.Connections = append(s.Connections, workspaceapi.EgressConnection{Name: "bad", Hosts: []string{"not a host"}})
	})
	assert.Len(t, table.Workspaces[0].Bindings, egressapi.MaxBindings)
}

// The gateway refuses a workspace of more than MaxHosts hosts, so a connection whose hosts would
// pass the bound gives none of them and the workspace keeps its own.
func TestEgress_GivesNoneOfAConnectionsHostsPastTheGatewaysBound(t *testing.T) {
	table := syncPolicy(t, func(_ *Egress, s *workspaceapi.EgressPolicySpec) {
		var hosts []string
		for i := range egressapi.MaxHosts - len(s.Hosts) + 1 {
			hosts = append(hosts, fmt.Sprintf("h%d.test", i))
		}
		s.Connections = []workspaceapi.EgressConnection{{Name: "wide", Hosts: hosts}}
	})
	assert.Equal(t, []string{"example.org", "*.github.com", "example.org:80"}, table.Workspaces[0].Hosts)
}

package node

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha2 "github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// fakeGateway holds the table it was given last, once the gateway's own check
// takes it, and loses it when lost is called, as a restarted gateway does.
type fakeGateway struct {
	mu   sync.Mutex
	held *egressapi.Table
	sets int
}

func (g *fakeGateway) SetTable(_ context.Context, t egressapi.Table) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sets++
	if _, err := t.Check(); err != nil {
		return err
	}
	g.held = &t
	return nil
}

func (g *fakeGateway) Health(context.Context) (egressapi.Health, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return egressapi.Health{Table: g.held != nil}, nil
}

func (g *fakeGateway) lost() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held = nil
}

func (g *fakeGateway) table(t *testing.T) egressapi.Table {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	require.NotNil(t, g.held, "the gateway holds a table")
	return *g.held
}

// fakePolicies lists the EgressPolicies it holds, and fails while err is set.
type fakePolicies struct {
	items []workspaceapi.EgressPolicy
	err   error
}

func (f *fakePolicies) EgressPolicies(context.Context) ([]workspaceapi.EgressPolicy, error) {
	return f.items, f.err
}

func egressPolicy(namespace, name, version string, hosts ...string) workspaceapi.EgressPolicy {
	return workspaceapi.EgressPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, ResourceVersion: version},
		Spec:       workspaceapi.EgressPolicySpec{Hosts: hosts},
	}
}

var (
	egressListen = netip.MustParseAddr("10.77.0.1")
	vmAddress    = netip.MustParseAddr("10.77.0.5")
)

// newEgress runs the test Pod, team-a/ws-1 of uid uid-1, whose VM has
// vmAddress, under a Pod annotated with policy (none when empty), beside the
// EgressPolicy web of team-a and one of the same name in team-b.
func newEgress(t *testing.T, policy string) (*Egress, *fakeGateway, *fakePolicies, *fakeRuntime) {
	t.Helper()
	rt := newFakeRuntime()
	rt.prefixes = []string{"10.77.0.0/24", "fd77::/64"}
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	rt.mu.Lock()
	rt.inspect["ctr-1"] = &v1alpha2.Machine{Addresses: []string{"fd77::5/64", vmAddress.String() + "/24"}}
	rt.mu.Unlock()
	pods := cleanPods()
	if policy != "" {
		pod := pods.pods["team-a/ws-1"]
		pod.Annotations = map[string]string{workspaceapi.AnnotationEgressPolicy: policy}
		pods.pods["team-a/ws-1"] = pod
	}
	policies := &fakePolicies{items: []workspaceapi.EgressPolicy{
		egressPolicy("team-a", "web", "1", "example.org", "*.github.com", "example.org:80"),
		egressPolicy("team-b", "web", "1", "other.org"),
		egressPolicy("team-b", "only-b", "1", "only-b.org"),
	}}
	gw := &fakeGateway{}
	opts := EgressOptions{Listen: egressListen, Forbidden: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}}
	return NewEgress(shim, pods, policies, gw, opts, time.Hour, testLog()), gw, policies, rt
}

func TestEgress_GivesTheGatewayEachVMByItsAddressWithTheHostsOfItsPodsPolicy(t *testing.T) {
	e, gw, _, _ := newEgress(t, "web")
	require.NoError(t, e.sync(t.Context()))

	table := gw.table(t)
	assert.Equal(t, egressListen, table.Listen)
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("fd77::/64"),
	}, table.Forbidden, "the configured prefixes and the Machine prefixes mvmd reports")
	assert.Equal(t, []egressapi.Workspace{{ID: "uid-1", Source: vmAddress, Hosts: []string{"example.org", "*.github.com", "example.org:80"}}},
		table.Workspaces, "the VM by its IPv4 address and its Pod's uid, with the hosts of its namespace's policy, not team-b's of the same name")
}

// A Pod reaches no host unless its annotation names an EgressPolicy of its own
// namespace whose hosts the gateway takes. The control is the Pod naming
// team-a/web, which gives it hosts (above).
func TestEgress_GivesAPodNoHostWithoutAPolicyOfItsNamespaceTheGatewayTakes(t *testing.T) {
	for name, policy := range map[string]string{
		"no annotation":                   "",
		"a policy its namespace lacks":    "absent",
		"another namespace's policy name": "only-b",
	} {
		t.Run(name, func(t *testing.T) {
			e, gw, _, _ := newEgress(t, policy)
			require.NoError(t, e.sync(t.Context()))
			require.Len(t, gw.table(t).Workspaces, 1, "the VM is in the table, so its connections are refused and recorded")
			assert.Empty(t, gw.table(t).Workspaces[0].Hosts)
		})
	}
	t.Run("a policy with a host the gateway refuses", func(t *testing.T) {
		e, gw, policies, _ := newEgress(t, "web")
		policies.items[0] = egressPolicy("team-a", "web", "2", "example.org", "10.0.0.1")
		require.NoError(t, e.sync(t.Context()))
		assert.Empty(t, gw.table(t).Workspaces[0].Hosts, "an address is not a host, and the whole policy is refused")
	})
}

// A VM mvmd does not run, as one asleep on the node's disk, has no address
// the gateway could know it by, and is left out.
func TestEgress_LeavesOutAVMMvmdDoesNotRun(t *testing.T) {
	e, gw, _, rt := newEgress(t, "web")
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Workspaces, 1, "control: the running VM is in the table")

	rt.mu.Lock()
	delete(rt.machines, "ctr-1")
	rt.mu.Unlock()
	require.NoError(t, e.sync(t.Context()))
	assert.Empty(t, gw.table(t).Workspaces)
}

// The table is set again when it changes or the gateway lost it, and not
// otherwise; a list that fails leaves the gateway's table as it was.
func TestEgress_SetsTheTableWhenItChangesOrTheGatewayLostIt(t *testing.T) {
	e, gw, policies, _ := newEgress(t, "web")
	require.NoError(t, e.sync(t.Context()))
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 1, gw.sets, "an unchanged table the gateway holds is not set again")

	policies.items[0] = egressPolicy("team-a", "web", "2", "example.net")
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 2, gw.sets)
	assert.Equal(t, []string{"example.net"}, gw.table(t).Workspaces[0].Hosts, "a changed policy reaches the gateway")

	gw.lost()
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 3, gw.sets, "a gateway that lost its table is given it again")

	policies.err = errors.New("the API server is away")
	policies.items[0] = egressPolicy("team-a", "web", "3", "example.com")
	assert.Error(t, e.sync(t.Context()))
	assert.Equal(t, []string{"example.net"}, gw.table(t).Workspaces[0].Hosts, "the gateway keeps the table it held")
}

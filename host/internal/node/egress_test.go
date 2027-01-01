package node

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/garamsh/sluice/sealed"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeGateway holds the table it was given last, once the gateway's own check
// takes it, with its rules opened with key as the gateway opens them, and
// loses it when lost is called, as a restarted gateway does. It answers key
// as its one key, and none when key is nil.
type fakeGateway struct {
	mu     sync.Mutex
	key    *ecdh.PrivateKey
	held   *egressapi.Table
	opened egressapi.Rules
	sets   int
	// took, unless nil, is told each table the gateway took.
	took func(egressapi.Table)
	// bounded is whether the last table came with a time to take it in.
	bounded bool
	// version is the gateway's release, authorities the certificate of each
	// workspace's CA, and away why it answers no certificate.
	version     string
	authorities map[string]string
	away        error
}

func (g *fakeGateway) Authority(_ context.Context, id string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.away != nil {
		return "", g.away
	}
	if certificate, ok := g.authorities[id]; ok {
		return certificate, nil
	}
	for _, w := range g.held.Workspaces {
		if w.ID == id && slices.ContainsFunc(w.Bindings, func(b egressapi.Binding) bool { return b.Secret.Caller == ConnectionCaller }) {
			return "the CA of " + id, nil
		}
	}
	return "", &egressapi.Error{Status: http.StatusNotFound, Message: "no CA"}
}

func (g *fakeGateway) SetTable(ctx context.Context, t egressapi.Table) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, g.bounded = ctx.Deadline()
	g.sets++
	rules, err := t.Check()
	if err != nil {
		return err
	}
	g.held = &t
	if g.took != nil {
		g.took(t)
	}
	g.opened = rules.Open(func(s egressapi.Secret) ([]byte, []byte, error) {
		if g.key == nil || s.KeyID != sealed.KeyID(g.key.PublicKey().Bytes()) {
			return nil, nil, errors.New("sealed to no key the gateway holds")
		}
		info, err := s.Fields().Info(sealed.ValueLabel)
		if err != nil {
			return nil, nil, err
		}
		v, err := sealed.Open(g.key, info, s.Sealed)
		return v, nil, err
	})
	return nil
}

func (g *fakeGateway) Keys(context.Context) ([]egressapi.Key, error) {
	if g.key == nil {
		return nil, nil
	}
	pub := g.key.PublicKey().Bytes()
	return []egressapi.Key{{ID: sealed.KeyID(pub), PublicKey: pub}}, nil
}

// workspace answers the opened rules of the workspace at source.
func (g *fakeGateway) workspace(t *testing.T, source netip.Addr) egressapi.Allowed {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.opened.Lookup(source)
	require.True(t, ok, "the gateway holds a workspace at %v", source)
	return a
}

func (g *fakeGateway) Health(context.Context) (egressapi.Health, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return egressapi.Health{Version: g.version, Table: g.held != nil}, nil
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
// EgressPolicy web of team-a and one of the same name in team-b. It reads no
// ModelProvider.
func newEgress(t *testing.T, policy string) (*Egress, *fakeGateway, *fakePolicies, *fakeRuntime) {
	t.Helper()
	return newEgressWith(t, policy, nil, testLog())
}

// newEgressWith is newEgress whose Egress reads providers, with the Secrets of
// the namespace sluice, unless providers is nil, and logs to log. Its gateway
// holds a key.
func newEgressWith(t *testing.T, policy string, providers *fakeProviders, log *slog.Logger) (*Egress, *fakeGateway, *fakePolicies, *fakeRuntime) {
	t.Helper()
	rt := newFakeRuntime()
	rt.set(func() { rt.prefixes = []string{"10.77.0.0/24", "fd77::/64"} })
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"fd77::5/64", vmAddress.String() + "/24"}}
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
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	gw := &fakeGateway{key: key}
	opts := EgressOptions{Listen: egressListen, Forbidden: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}}
	var store ModelProviderStore
	if providers != nil {
		opts.SecretNamespace, store = "sluice", providers
	}
	return NewEgress(shim, pods, nil, policies, store, gw, opts, time.Hour, log), gw, policies, rt
}

func TestEgress_GivesTheGatewayEachVMByItsAddressWithTheHostsOfItsPodsPolicy(t *testing.T) {
	e, gw, _, _ := newEgress(t, "web")
	require.NoError(t, e.sync(t.Context()))

	table := gw.table(t)
	assert.Equal(t, egressListen, table.Listen)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}, table.Forbidden, "the configured prefixes")
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("fd77::/64")},
		table.WorkspacePrefixes, "the Machine prefixes micad reports")
	_, err := table.Check()
	require.NoError(t, err, "the gateway takes the table")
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

// A VM micad does not run, as one asleep on the node's disk, has no address
// the gateway could know it by, and is left out.
func TestEgress_LeavesOutAVMMicadDoesNotRun(t *testing.T) {
	e, gw, _, rt := newEgress(t, "web")
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Workspaces, 1, "control: the running VM is in the table")

	rt.mu.Lock()
	delete(rt.machines, "pod-1")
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

package plugin_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapifake"
	"github.com/garamsh/mica/mica/internal/plugin"
)

const builderBase = "sha256:4444444444444444444444444444444444444444444444444444444444444444"

// node is a fake node that numbers its VMs in 10.77.0.0/24, its deadline armed.
func node(t *testing.T, options ...runtimeapifake.Option) v1alpha2.RuntimeServiceClient {
	t.Helper()
	client := v1alpha2.NewRuntimeServiceClient(runtimeapifake.New(append(options, runtimeapifake.WithPullable(builderBase, 32<<20))...).Dial(t))
	_, err := client.RenewDeadline(t.Context(), &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Hour), RenewalNumber: 1})
	require.NoError(t, err)
	return client
}

// gateway answers sluice's control API with the tables it was given.
type gateway struct {
	mu     sync.Mutex
	tables []egressapi.Table
}

func (g *gateway) last() egressapi.Table {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tables[len(g.tables)-1]
}

func startGateway(t *testing.T, tables ...egressapi.Table) (*gateway, *plugin.Gateway) {
	t.Helper()
	g := &gateway{tables: tables}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+egressapi.HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		h := egressapi.Health{}
		if len(g.tables) > 0 {
			h = egressapi.Health{Table: true, Workspaces: len(g.tables[len(g.tables)-1].Workspaces)}
		}
		_ = json.NewEncoder(w).Encode(h)
	})
	mux.HandleFunc("PUT "+egressapi.TablePath, func(w http.ResponseWriter, r *http.Request) {
		var table egressapi.Table
		err := json.NewDecoder(r.Body).Decode(&table)
		if err == nil {
			_, err = table.Check()
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(egressapi.ErrorAnswer{Message: err.Error()})
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.tables = append(g.tables, table)
		w.WriteHeader(http.StatusNoContent)
	})
	socket := filepath.Join(t.TempDir(), "sluice.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Minute}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return g, &plugin.Gateway{API: egressapi.NewClient(socket), Listen: netip.MustParseAddr("10.77.255.1")}
}

var spec = plugin.Spec{Image: "registry.example/base@" + builderBase, CPU: 1, MemoryBytes: 1 << 29, RootDiskBytes: 1 << 30}

// The builder VM is the gateway's one workspace, on the internet, by the address its node gave it,
// and the gateway serves nothing once the VM is gone.
func TestRuntime_GivesItsGatewayTheBuilderVMWhileItLives(t *testing.T) {
	client := node(t, runtimeapifake.WithMachinePrefix(netip.MustParsePrefix("10.77.0.0/24")))
	g, own := startGateway(t)
	r := &plugin.Runtime{Client: client, Gateway: own}

	require.NoError(t, r.Create(t.Context(), "vm", spec))
	vm, err := client.InspectMachine(t.Context(), &v1alpha2.InspectMachineRequest{MachineId: "vm"})
	require.NoError(t, err)
	require.Len(t, vm.GetMachine().GetAddresses(), 1)
	assert.Equal(t, egressapi.Table{
		Listen:            netip.MustParseAddr("10.77.255.1"),
		WorkspacePrefixes: []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")},
		Forbidden:         []netip.Prefix{},
		Workspaces:        []egressapi.Workspace{{ID: "vm", Source: netip.MustParseAddr(vm.GetMachine().GetAddresses()[0]), Hosts: []string{}, Internet: true}},
	}, g.last())

	require.NoError(t, r.Delete(t.Context(), "vm"))
	assert.Empty(t, g.last().Workspaces)
}

// A table is set whole, so a build refuses a gateway that serves something already, before it makes
// its VM, and leaves that table as it is.
func TestRuntime_RefusesAGatewayThatServesSomethingElse(t *testing.T) {
	client := node(t, runtimeapifake.WithMachinePrefix(netip.MustParsePrefix("10.77.0.0/24")))
	g, own := startGateway(t, egressapi.Table{Workspaces: []egressapi.Workspace{{ID: "someone"}}})

	err := (&plugin.Runtime{Client: client, Gateway: own}).Create(t.Context(), "vm", spec)

	require.ErrorContains(t, err, "serves 1 already, and a build needs one of its own")
	assert.Equal(t, "someone", g.last().Workspaces[0].ID)
	listed, err := client.ListMachines(t.Context(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	assert.Empty(t, listed.GetMachines())
}

// A VM the gateway cannot be given is deleted again, not left without the internet its build needs.
func TestRuntime_DeletesAVMItsGatewayCannotKnow(t *testing.T) {
	client := node(t)
	_, own := startGateway(t)

	err := (&plugin.Runtime{Client: client, Gateway: own}).Create(t.Context(), "vm", spec)

	require.ErrorContains(t, err, "has no IPv4 address")
	listed, err := client.ListMachines(t.Context(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	assert.Empty(t, listed.GetMachines())
}

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egress/egresstest"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/sluice/egressapi"
)

func TestGatewayForbidden_ASingleHostForbidsItsMachinePrefixes(t *testing.T) {
	// A single host has no management prefix and no mesh. Machine A at 10.77.0.5 is inside the
	// Machine prefix, so a gateway destination of Machine B that resolves to A is refused (#1025).
	forbidden, err := gatewayForbidden(nil, "", []string{"10.77.0.0/24"}, nil)
	require.NoError(t, err)
	got := forbidden()
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")}, got)
	a := netip.MustParseAddr("10.77.0.5")
	assert.True(t, got[0].Contains(a), "Machine A's address is forbidden")
	assert.False(t, got[0].Contains(netip.MustParseAddr("10.79.2.1")), "control: an address outside the Machine prefix is not")
}

func TestGatewayForbidden_AnOrchHostForbidsItsPrefixesTheManagementPrefixAndTheMeshPool(t *testing.T) {
	mesh := &fakeMesh{}
	forbidden, err := gatewayForbidden(
		[]netip.Prefix{netip.MustParsePrefix("192.168.0.0/24")}, "10.78.0.0/24",
		[]string{"10.77.1.0/24", "fd00:77::/64"}, meshForbidden(mesh))
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.77.1.0/24"), netip.MustParsePrefix("10.78.0.0/24"),
		netip.MustParsePrefix("192.168.0.0/24"), netip.MustParsePrefix("fd00:77::/64"),
	}, forbidden(), "before orch declares its mesh, the rest is forbidden, sorted")

	mesh.peers = []network.Peer{{Name: "node-2", Prefixes: []netip.Prefix{netip.MustParsePrefix("10.77.2.0/24")}, Mesh: netip.MustParseAddr("100.64.0.2")}}
	got := forbidden()
	assert.Contains(t, got, netip.MustParsePrefix("10.77.2.0/24"), "another host's Machine prefix, read at the next call")
	assert.Contains(t, got, netip.MustParsePrefix("100.64.0.2/32"), "another host's mesh address, when orch declared no pool")

	mesh.pool = netip.MustParsePrefix("100.64.0.0/24")
	assert.Contains(t, forbidden(), mesh.pool, "the mesh pool orch declares")
}

// fakeMesh stands for the network manager's view of orch's mesh.
type fakeMesh struct {
	pool  netip.Prefix
	peers []network.Peer
}

func (m *fakeMesh) MeshPool() netip.Prefix { return m.pool }
func (m *fakeMesh) Peers() []network.Peer  { return m.peers }

func TestGatewayForbidden_MasksAndListsEachPrefixOnce(t *testing.T) {
	forbidden, err := gatewayForbidden(
		[]netip.Prefix{netip.MustParsePrefix("10.78.0.0/24")}, "10.78.0.1/24", []string{"10.77.0.1/24"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("10.78.0.0/24")}, forbidden())
}

func TestGatewayForbidden_RefusesAPrefixItCannotRead(t *testing.T) {
	_, err := gatewayForbidden(nil, "10.78.0.0", nil, nil)
	assert.ErrorContains(t, err, "--management-prefix")
	_, err = gatewayForbidden(nil, "", []string{"no prefix"}, nil)
	assert.ErrorContains(t, err, "Machine prefix")
}

// infoRuntime is an mvmd whose runtime info answers info, or err, and which holds no microVM.
type infoRuntime struct {
	mvmd.Runtime
	info mvmd.Info
	err  error
}

func (r infoRuntime) Info(context.Context) (mvmd.Info, error) { return r.info, r.err }
func (r infoRuntime) ListMachines(context.Context) ([]mvmd.Machine, error) {
	return nil, nil
}

func egressStartFor(t *testing.T, fake *egresstest.Gateway, rt mvmd.Runtime, mesh func() []netip.Prefix) egressStart {
	return egressStart{
		control: egressapi.NewClient(fake.Socket), gw: netip.MustParseAddr("10.77.1.1"),
		forbidden: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/24")}, management: "10.78.0.0/24", mesh: mesh,
		file: filepath.Join(t.TempDir(), "egress.json"), rt: rt, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestStartEgress_TheFirstTableForbidsTheFlagsTheMachinePrefixesAndTheMesh(t *testing.T) {
	fake := egresstest.Start(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rt := infoRuntime{info: mvmd.Info{MachinePrefixes: []string{"10.77.1.0/24"}}}
	mesh := func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("100.64.0.0/24")} }
	_, err := startEgress(ctx, egressStartFor(t, fake, rt, mesh))
	require.NoError(t, err)

	var tb egressapi.Table
	require.Eventually(t, func() bool {
		var held bool
		tb, held = fake.Table()
		return held
	}, 5*time.Second, 10*time.Millisecond, "the first check sets the table")
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.77.1.0/24"), netip.MustParsePrefix("10.78.0.0/24"),
		netip.MustParsePrefix("100.64.0.0/24"), netip.MustParsePrefix("192.168.0.0/24"),
	}, tb.Forbidden)
}

func TestStartEgress_FailsWithoutMvmdsMachinePrefixes(t *testing.T) {
	fake := egresstest.Start(t)
	_, err := startEgress(context.Background(), egressStartFor(t, fake, infoRuntime{err: errors.New("mvmd is down")}, nil))
	assert.ErrorContains(t, err, "Machine prefixes", "no gateway runs on a table without them")
	_, err = startEgress(context.Background(), egressStartFor(t, fake, infoRuntime{info: mvmd.Info{MachinePrefixes: []string{"no prefix"}}}, nil))
	assert.ErrorContains(t, err, "Machine prefix")
	_, held := fake.Table()
	assert.False(t, held, "neither set a table")
}

func TestHostMesh_IsNoneOnAHostWithNoNetworkManager(t *testing.T) {
	assert.Nil(t, hostMesh(nil), "a single host has no mesh")
}

func TestGatewayUID_IsTheIDTheHostGaveTheGatewaysUser(t *testing.T) {
	var asked string
	uid, err := gatewayUID(func(name string) (*user.User, error) {
		asked = name
		return &user.User{Username: name, Uid: "991"}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(991), uid, "the ID the sluice package's user was given, not a fixed one (ADR 0151)")
	assert.Equal(t, "sluice", asked)
}

func TestGatewayUID_RefusesAHostWithNoGatewayUser(t *testing.T) {
	_, err := gatewayUID(func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) })
	require.ErrorContains(t, err, "install the sluice package")
	_, err = gatewayUID(func(name string) (*user.User, error) { return &user.User{Username: name, Uid: "S-1-5-18"}, nil })
	require.ErrorContains(t, err, "not a number", "control: a user found with an ID that is no number is refused too")
}

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/user"
	"slices"
	"strconv"
	"time"

	"github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/wire"
)

// egressCheckInterval is how often hostd checks the egress gateway's health, and sets its table
// again when it holds none, as after its restart.
const egressCheckInterval = 5 * time.Second

// hostRootFiles are where the distributions hostd runs on keep the bundle of trusted roots, the
// first that exists being the host's.
var hostRootFiles = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"}

// hostRoots returns the first of hostRootFiles that exists, or "" when none does.
func hostRoots() string {
	for _, f := range hostRootFiles {
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

// gatewayUID returns the ID of the egress gateway's user, wire.EgressUser, as lookup finds it: the
// sluice package makes the user with an ID the host picks, and the rule that holds the gateway to
// no mail port names that ID (ADR 0105, ADR 0151). It fails when the host has no such user, which
// is a host whose gateway is not installed.
func gatewayUID(lookup func(string) (*user.User, error)) (uint32, error) {
	u, err := lookup(wire.EgressUser)
	if err != nil {
		return 0, fmt.Errorf("the egress gateway's user %s: %w; install the sluice package mvm-hostd depends on", wire.EgressUser, err)
	}
	id, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("the egress gateway's user %s has the ID %q, not a number", wire.EgressUser, u.Uid)
	}
	return uint32(id), nil
}

// egressStart is what startEgress makes hostd's side of the egress gateway from.
type egressStart struct {
	// control is the gateway's control API, at wire.EgressControlSocket.
	control egress.Control
	// gw is --machine-gateway, where the gateway listens.
	gw netip.Addr
	// forbidden is --forbidden-prefix, management --management-prefix, and mesh hostMesh's answer.
	forbidden  []netip.Prefix
	management string
	mesh       func() []netip.Prefix
	// file is --egress-state.
	file string
	rt   mvmd.Runtime
	log  *slog.Logger
}

// startEgress makes hostd's side of the egress gateway that listens at s.gw (naru ADR 0081): it
// keeps the workspaces in s.file, drops those whose microVM mvmd no longer holds, at start and at
// each check, and checks the gateway's health until ctx ends, setting its table at the first check.
// The table forbids what gatewayForbidden answers.
func startEgress(ctx context.Context, s egressStart) (*egress.Gateway, error) {
	lctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	info, err := s.rt.Info(lctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read mvmd's Machine prefixes for the egress gateway: %w", err)
	}
	refused, err := gatewayForbidden(s.forbidden, s.management, info.MachinePrefixes, s.mesh)
	if err != nil {
		return nil, err
	}
	rt := s.rt
	g, err := egress.New(egress.Config{
		Control: s.control, Listen: s.gw, Forbidden: refused, File: s.file,
		Live: func(ctx context.Context) (map[string]netip.Addr, error) { return liveMachines(ctx, rt) }, Log: s.log,
	})
	if err != nil {
		return nil, fmt.Errorf("--egress-state: %w", err)
	}
	live, err := liveMachines(lctx, rt)
	if err != nil {
		return nil, fmt.Errorf("cannot list mvmd's machines for the egress gateway: %w", err)
	}
	if err := g.Keep(live); err != nil {
		return nil, fmt.Errorf("--egress-state: %w", err)
	}
	go g.Run(ctx, egressCheckInterval)
	return g, nil
}

// gatewayForbidden answers the prefixes no destination of the egress gateway may resolve into
// (ADR 0081 item 3), each masked and listed once: forbidden (--forbidden-prefix), management
// (--management-prefix) when it is set, the prefixes mvmd gives this host's Machines' addresses
// from, read at hostd's start, and what mesh answers at each call, when it is not nil.
func gatewayForbidden(forbidden []netip.Prefix, management string, machinePrefixes []string, mesh func() []netip.Prefix) (func() []netip.Prefix, error) {
	fixed := slices.Clone(forbidden)
	if management != "" {
		p, err := netip.ParsePrefix(management)
		if err != nil {
			return nil, fmt.Errorf("--management-prefix: %w", err)
		}
		fixed = append(fixed, p.Masked())
	}
	for _, c := range machinePrefixes {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("mvmd's Machine prefix %q: %w", c, err)
		}
		fixed = append(fixed, p.Masked())
	}
	return func() []netip.Prefix {
		out := slices.Clone(fixed)
		if mesh != nil {
			for _, p := range mesh() {
				out = append(out, p.Masked())
			}
		}
		slices.SortFunc(out, netip.Prefix.Compare)
		return slices.Compact(out)
	}, nil
}

// hostMesh is meshForbidden of the host's network manager, and nil on a host with none, which has
// no mesh: a single host's.
func hostMesh(m *network.Manager) func() []netip.Prefix {
	if m == nil {
		return nil
	}
	return meshForbidden(m)
}

// meshForbidden answers, at each call, what of orch's mesh m holds: the mesh pool orch declared,
// and each peer's Machine prefixes and mesh address, which a pool need not hold.
func meshForbidden(m interface {
	MeshPool() netip.Prefix
	Peers() []network.Peer
}) func() []netip.Prefix {
	return func() []netip.Prefix {
		var out []netip.Prefix
		if p := m.MeshPool(); p.IsValid() {
			out = append(out, p)
		}
		for _, peer := range m.Peers() {
			out = append(out, peer.Prefixes...)
			if peer.Mesh.IsValid() {
				out = append(out, netip.PrefixFrom(peer.Mesh, peer.Mesh.BitLen()))
			}
		}
		return out
	}
}

// liveMachines answers the first IPv4 address of each Machine mvmd holds, by its name.
func liveMachines(ctx context.Context, rt mvmd.Runtime) (map[string]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ms, err := rt.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	live := map[string]netip.Addr{}
	for _, m := range ms {
		for _, a := range m.Addresses {
			if addr, err := netip.ParseAddr(a); err == nil && addr.Is4() {
				live[m.ID] = addr
				break
			}
		}
	}
	return live, nil
}

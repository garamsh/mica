package plugin

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/garamsh/sluice/egressapi"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Gateway is an egress gateway of the builds' own, the only way a builder VM reaches the internet
// (ADR 0262): a build gives it the VM it runs, and takes it back with the VM.
type Gateway struct {
	API *egressapi.Client
	// Listen is the address the gateway listens on, which the node's micad sends its VMs to
	// (network.gateway.address).
	Listen netip.Addr
}

// free refuses a gateway that serves a workspace already. A table is set whole, so a build on a
// cluster node's gateway would take every workspace of the node off the network.
func (g *Gateway) free(ctx context.Context) error {
	h, err := g.API.Health(ctx)
	if err != nil {
		return fmt.Errorf("ask the egress gateway: %w", err)
	}
	if h.Workspaces > 0 {
		return fmt.Errorf("the egress gateway serves %d already, and a build needs one of its own: start another for it, or start this one again if an earlier build left its VM there", h.Workspaces)
	}
	return nil
}

// admit makes vm, whose node numbers its VMs in prefixes, the gateway's one workspace, and puts it
// on the internet: every public address by TCP, as a Feature downloads from wherever it likes.
func (g *Gateway) admit(ctx context.Context, vm *v1alpha2.Machine, prefixes []string) error {
	table := egressapi.Table{Listen: g.Listen, Forbidden: []netip.Prefix{}, Workspaces: []egressapi.Workspace{}}
	for _, s := range prefixes {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return fmt.Errorf("the node's Machine prefix %q: %w", s, err)
		}
		table.WorkspacePrefixes = append(table.WorkspacePrefixes, p)
	}
	if vm != nil {
		source, err := ipv4Of(vm)
		if err != nil {
			return err
		}
		table.Workspaces = append(table.Workspaces, egressapi.Workspace{ID: vm.GetId(), Source: source, Hosts: []string{}, Internet: true})
	}
	if err := g.API.SetTable(ctx, table); err != nil {
		return fmt.Errorf("set the egress gateway's table: %w", err)
	}
	return nil
}

// ipv4Of is the VM's IPv4 address, the one a gateway knows it by: no IPv6 leaves a VM.
func ipv4Of(vm *v1alpha2.Machine) (netip.Addr, error) {
	for _, s := range vm.GetAddresses() {
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
			return a, nil
		}
	}
	return netip.Addr{}, errors.New("the builder VM has no IPv4 address, which the egress gateway knows it by: the node's micad needs network.ipv4_prefix")
}

package hostnet

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// adoptLegacy moves what a daemon of another network name made under the
// default names, before every daemon had a name of its own, to the daemon's
// own names: the tap of each of its Machines, found by the Machine's
// identifier, and each free slot whose addresses are inside its prefixes. A
// tap it cannot tell is its own is left for the daemon whose it is. Once no
// tap of the default names is left, the tables of the default name, whose
// rules match no tap any more, are deleted. A daemon of the default name has
// nothing to move. Callers hold n.mu.
func (n *Network) adoptLegacy(machines []machine.Machine) error {
	legacy := namesOf(DefaultName)
	if n.names == legacy {
		return nil
	}
	var errs []error
	for _, m := range machines {
		if m.Network.MAC == "" {
			continue
		}
		if err := renameTap(legacy.tapName(m.ID), n.names.tapName(m.ID)); err != nil {
			errs = append(errs, err)
		}
	}
	links, err := dump(netlink.LinkList)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list links: %w", err))...)
	}
	for _, l := range links {
		name := l.Attrs().Name
		if l.Type() != "tuntap" || !legacy.isSlotName(name) || !n.inPrefixes(l.Attrs().Alias) {
			continue
		}
		next := n.names.slot + strings.TrimPrefix(name, legacy.slot)
		if err := renameTap(name, next); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return dropLegacyTables(legacy)
}

// inPrefixes reports whether the alias is a slot's whose addresses are all
// inside the daemon's prefixes.
func (n *Network) inPrefixes(alias string) bool {
	addrs, ok := slotAddrs(alias)
	if !ok {
		return false
	}
	for _, a := range addrs {
		if !n.cfg.IPv4Prefix.Contains(a) && !n.cfg.IPv6Prefix.Contains(a) {
			return false
		}
	}
	return true
}

// renameTap renames the tap from to the name to, its link down for the rename
// and up again after it if it was up. A VMM attached to it keeps its
// descriptor. A tap that is not there is nothing to rename.
func renameTap(from, to string) error {
	link, err := linkOf(from)
	if err != nil || link == nil {
		return err
	}
	if link.Type() != "tuntap" {
		return nil
	}
	up := link.Attrs().Flags&net.FlagUp != 0
	if up {
		if err := netlink.LinkSetDown(link); err != nil {
			return fmt.Errorf("set %s down to rename it: %w", from, err)
		}
	}
	if err := netlink.LinkSetName(link, to); err != nil {
		return fmt.Errorf("rename %s to %s: %w", from, to, err)
	}
	if up {
		if err := netlink.LinkSetUp(link); err != nil {
			return fmt.Errorf("set %s up after its rename: %w", to, err)
		}
	}
	return nil
}

// dropLegacyTables deletes the tables of the default names once no tap of
// those names is left, so that no daemon still uses them.
func dropLegacyTables(legacy names) error {
	links, err := dump(netlink.LinkList)
	if err != nil {
		return fmt.Errorf("list links: %w", err)
	}
	for _, l := range links {
		if name := l.Attrs().Name; l.Type() == "tuntap" && (legacy.isTapName(name) || legacy.isSlotName(name)) {
			return nil
		}
	}
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	tabs, err := c.ListTables()
	if err != nil {
		return fmt.Errorf("list tables: %w", err)
	}
	t := legacy.tables()
	dropped := false
	for _, have := range tabs {
		for _, want := range []*nftables.Table{t.netdev, t.inet} {
			if have.Name == want.Name && have.Family == want.Family {
				c.DelTable(want)
				dropped = true
			}
		}
	}
	if !dropped {
		return nil
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("delete the tables of the default name: %w", err)
	}
	return nil
}

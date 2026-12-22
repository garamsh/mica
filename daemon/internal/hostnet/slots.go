package hostnet

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// A slot is a network prepared before any Machine asks for it (ADR 0118 item
// 2): a tap with its link down, owned by no VMM user, holding the host's
// gateway addresses, and one address per family the node serves that is the
// slot's own. A Machine that asks for no address takes a free slot at
// Allocate, so its addresses are the slot's, and its Apply renames the slot's
// tap to the Machine's tap and commits its rules, in the order of ADR 0012. Its
// Withdraw takes the rules, the routes and the owner away and renames the tap
// back to a slot name, so the next Apply, or the next Machine, uses the same
// device and the same addresses.
//
// A slot's addresses are written in its tap's alias, which moves with the
// device when it is renamed, so a restart finds every slot again from the
// kernel and the records alone.
const (
	// slotAlias starts the alias of a slot's tap; the slot's addresses follow
	// it, separated by spaces.
	slotAlias = "mvmd-slot"
	// tapFlags are the flags a tap is created with, which attaching to it
	// again to change its owner must repeat.
	tapFlags = unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR
)

// slot is one prepared network: the name its tap has now and its addresses.
type slot struct {
	tap   string
	addrs []netip.Addr
}

// slotName is the name of the free slot's tap of the index.
// A free slot's tap starts with names.slot and a Machine's with names.tap, so
// the masquerade, which skips what leaves by a Machine's tap, and
// reconciliation tell the two apart.
func (nm names) slotName(i int) string {
	return fmt.Sprintf("%s%0*x", nm.slot, tapHexLen, i)
}

// isSlotName reports whether the name has the exact form slotName makes.
func (nm names) isSlotName(name string) bool {
	rest, ok := strings.CutPrefix(name, nm.slot)
	if !ok || len(rest) != tapHexLen {
		return false
	}
	return strings.Trim(rest, "0123456789abcdef") == ""
}

// aliasOf is the alias that records the slot's addresses on its tap.
func aliasOf(addrs []netip.Addr) string {
	parts := []string{slotAlias}
	for _, a := range addrs {
		parts = append(parts, a.String())
	}
	return strings.Join(parts, " ")
}

// slotAddrs reads the slot's addresses from its tap's alias. It reports false
// for a tap that is no slot's.
func slotAddrs(alias string) ([]netip.Addr, bool) {
	fields := strings.Fields(alias)
	if len(fields) < 2 || fields[0] != slotAlias {
		return nil, false
	}
	addrs := make([]netip.Addr, 0, len(fields)-1)
	for _, f := range fields[1:] {
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, false
		}
		addrs = append(addrs, a)
	}
	return addrs, true
}

// sameAddrs reports whether a and b hold the same addresses, in any order.
func sameAddrs(a, b []netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}

// takeSlot gives the Machine id a free slot, the first one, which a returned
// slot is put before the others as. It reports false when the pool is empty.
// Callers hold n.mu.
func (n *Network) takeSlot(id machine.MachineID) (slot, bool) {
	if len(n.free) == 0 {
		return slot{}, false
	}
	s := n.free[0]
	n.free = slices.Delete(n.free, 0, 1)
	n.taken[id] = s
	n.kick()
	return s, true
}

// dissolve deletes the free slots that hold any of the addresses, so that a
// Machine that asks for one of them gets it. Callers hold n.mu.
func (n *Network) dissolve(addrs []netip.Addr) error {
	var errs []error
	n.free = slices.DeleteFunc(n.free, func(s slot) bool {
		if !slices.ContainsFunc(s.addrs, func(a netip.Addr) bool { return slices.Contains(addrs, a) }) {
			return false
		}
		if err := deleteSlotTap(s.tap); err != nil {
			errs = append(errs, err)
			return false
		}
		return true
	})
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	n.kick()
	return nil
}

// giveBack puts the slot the Machine id held back in the pool, before the
// others, so it is the next one taken. A pool that is full then lets go of its
// last slot. Callers hold n.mu.
func (n *Network) giveBack(id machine.MachineID) error {
	s, ok := n.taken[id]
	if !ok {
		return nil
	}
	delete(n.taken, id)
	n.free = slices.Insert(n.free, 0, s)
	var errs []error
	for len(n.free) > n.cfg.PoolSize {
		last := n.free[len(n.free)-1]
		if err := deleteSlotTap(last.tap); err != nil {
			errs = append(errs, err)
			break
		}
		n.free = n.free[:len(n.free)-1]
	}
	return errors.Join(errs...)
}

// fill makes slots until the pool holds PoolSize free ones or the node has no
// address left for another. Callers hold n.mu.
func (n *Network) fill() error {
	for len(n.free) < n.cfg.PoolSize && !n.closed {
		s, err := n.makeSlot()
		if errors.Is(err, machine.ErrNoFreeAddress) {
			// Every address is a Machine's or a slot's: the pool waits for
			// a slot to be given back.
			return nil
		}
		if err != nil {
			return err
		}
		n.free = append(n.free, s)
	}
	return nil
}

// kick starts filling the pool in the background, unless that is running or
// the adapter is closed. Callers hold n.mu.
func (n *Network) kick() {
	if n.filling || n.closed || len(n.free) >= n.cfg.PoolSize {
		return
	}
	n.filling = true
	n.fillers.Go(func() {
		for {
			n.mu.Lock()
			if n.closed || len(n.free) >= n.cfg.PoolSize {
				n.filling = false
				n.mu.Unlock()
				return
			}
			s, err := n.makeSlot()
			if errors.Is(err, machine.ErrNoFreeAddress) {
				n.filling = false
				n.mu.Unlock()
				return
			}
			if err != nil {
				n.filling = false
				n.mu.Unlock()
				slog.Warn("the network slot pool could not be filled", "error", err)
				return
			}
			n.free = append(n.free, s)
			n.mu.Unlock()
		}
	})
}

// makeSlot prepares one slot: it takes the lowest free address of each family,
// creates the tap with its link down under the first unused slot name, records
// the addresses in its alias and gives it the host's gateway addresses. The
// tables are created too, so the Machine that takes the slot commits only its
// own chains. A failure removes the tap. Callers hold n.mu.
func (n *Network) makeSlot() (slot, error) {
	var addrs []netip.Addr
	for _, p := range []netip.Prefix{n.cfg.IPv4Prefix, n.cfg.IPv6Prefix} {
		if !p.IsValid() {
			continue
		}
		a, err := n.freeAddress(p)
		if err != nil {
			return slot{}, err
		}
		addrs = append(addrs, a)
	}
	name, err := n.unusedSlotName()
	if err != nil {
		return slot{}, err
	}
	if err := n.ensureBase(); err != nil {
		return slot{}, err
	}
	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{Name: name},
		Mode:      netlink.TUNTAP_MODE_TAP,
		Flags:     netlink.TUNTAP_NO_PI | netlink.TUNTAP_VNET_HDR,
	}
	if err := netlink.LinkAdd(tap); err != nil {
		return slot{}, fmt.Errorf("create the slot tap %s: %w", name, err)
	}
	if err := prepareSlotTap(name, addrs, n.cfg); err != nil {
		return slot{}, errors.Join(err, deleteSlotTap(name))
	}
	return slot{tap: name, addrs: addrs}, nil
}

// prepareSlotTap sets the tap's addr_gen_mode, its alias and the host's
// gateway addresses of the families the node serves, with its link down.
func prepareSlotTap(name string, addrs []netip.Addr, cfg Config) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("look up the slot tap %s: %w", name, err)
	}
	if err := netlink.LinkSetIP6AddrGenMode(link, addrGenModeNone); err != nil {
		return fmt.Errorf("set addr_gen_mode on the slot tap %s: %w", name, err)
	}
	if err := netlink.LinkSetAlias(link, aliasOf(addrs)); err != nil {
		return fmt.Errorf("record the addresses of the slot tap %s: %w", name, err)
	}
	return addGateways(link, cfg.IPv4Prefix.IsValid(), cfg.IPv6Prefix.IsValid(), cfg.IPv4Gateway)
}

// addGateways gives the tap the host's gateway address of each family, keeping
// one that is there.
func addGateways(link netlink.Link, v4, v6 bool, gw4 netip.Addr) error {
	name := link.Attrs().Name
	if v4 {
		if err := netlink.AddrReplace(link, &netlink.Addr{IPNet: hostNet(gw4)}); err != nil {
			return fmt.Errorf("add the IPv4 gateway %s to %s: %w", gw4, name, err)
		}
	}
	if v6 {
		gateway := &netlink.Addr{IPNet: &net.IPNet{IP: linkLocalGateway.AsSlice(), Mask: net.CIDRMask(64, 128)}, Flags: unix.IFA_F_NODAD}
		if err := netlink.AddrReplace(link, gateway); err != nil {
			return fmt.Errorf("add %s to %s: %w", linkLocalGateway, name, err)
		}
	}
	return nil
}

// unusedSlotName is the lowest slot name no slot and no device has. Callers
// hold n.mu.
func (n *Network) unusedSlotName() (string, error) {
	used := make(map[string]bool)
	for _, s := range n.free {
		used[s.tap] = true
	}
	for _, s := range n.taken {
		used[s.tap] = true
	}
	for i := 0; ; i++ {
		name := n.names.slotName(i)
		if used[name] {
			continue
		}
		link, err := linkOf(name)
		if err != nil {
			return "", err
		}
		if link == nil {
			return name, nil
		}
	}
}

// ensureBase creates the tables and their base chains if the kernel lacks
// them, so a Machine's Apply adds only its own chains.
func (n *Network) ensureBase() error {
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	have, err := view(c, n.names.tap)
	if err != nil {
		return err
	}
	if have.inetTable {
		return nil
	}
	n.addBase(c, n.names.tables())
	if err := c.Flush(); err != nil {
		return fmt.Errorf("create the tables: %w", err)
	}
	return nil
}

// adoptSlot renames the slot's tap, whose link is down, to the Machine's tap
// and makes the Machine's VMM user its owner (ADR 0011).
func adoptSlot(s slot, m machineNet) (netlink.Link, error) {
	link, err := netlink.LinkByName(s.tap)
	if err != nil {
		return nil, fmt.Errorf("look up the slot tap %s: %w", s.tap, err)
	}
	if err := netlink.LinkSetName(link, m.tap); err != nil {
		return nil, fmt.Errorf("rename the slot tap %s to %s: %w", s.tap, m.tap, err)
	}
	if err := setTapOwner(m.tap, m.user.UID, m.user.GID); err != nil {
		return nil, err
	}
	link, err = netlink.LinkByName(m.tap)
	if err != nil {
		return nil, fmt.Errorf("look up tap %s: %w", m.tap, err)
	}
	return link, nil
}

// reslot returns a tap that carries a slot's alias to the pool's state: its
// owner is root again, its routes are removed, its addresses are the host's
// gateways only, and it is renamed to an unused slot name, which it returns.
// The link is down and its rules are gone. Callers hold n.mu.
func (n *Network) reslot(link netlink.Link) (string, error) {
	name := link.Attrs().Name
	if err := setTapOwner(name, 0, 0); err != nil {
		return "", err
	}
	routes, err := dump(func() ([]netlink.Route, error) {
		return netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{LinkIndex: link.Attrs().Index}, netlink.RT_FILTER_OIF)
	})
	if err != nil {
		return "", fmt.Errorf("list the routes of %s: %w", name, err)
	}
	for _, r := range routes {
		if r.Protocol == unix.RTPROT_KERNEL {
			continue
		}
		if err := netlink.RouteDel(&r); err != nil {
			return "", fmt.Errorf("remove the route %s of %s: %w", r.Dst, name, err)
		}
	}
	if err := addGateways(link, n.cfg.IPv4Prefix.IsValid(), n.cfg.IPv6Prefix.IsValid(), n.cfg.IPv4Gateway); err != nil {
		return "", err
	}
	next, err := n.unusedSlotName()
	if err != nil {
		return "", err
	}
	if err := netlink.LinkSetName(link, next); err != nil {
		return "", fmt.Errorf("rename %s to the slot tap %s: %w", name, next, err)
	}
	return next, nil
}

// slotTaps lists the free slots' taps in the namespace, by name.
func (nm names) slotTaps() (map[string]netlink.Link, error) {
	links, err := dump(netlink.LinkList)
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	taps := make(map[string]netlink.Link)
	for _, l := range links {
		if l.Type() == "tuntap" && nm.isSlotName(l.Attrs().Name) {
			taps[l.Attrs().Name] = l
		}
	}
	return taps, nil
}

// deleteSlotTap deletes the named slot tap; one that is gone is skipped.
func deleteSlotTap(name string) error {
	link, err := linkOf(name)
	if err != nil || link == nil {
		return err
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete the slot tap %s: %w", name, err)
	}
	return nil
}

// setTapOwner attaches to the persistent tap as its creator did and makes uid
// and gid its owner, so that the VMM running as them attaches without
// privilege. Closing the descriptor leaves the tap as it was otherwise.
func setTapOwner(name string, uid, gid uint32) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/net/tun: %w", err)
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return fmt.Errorf("name the tap %s: %w", name, err)
	}
	ifr.SetUint16(tapFlags)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		return fmt.Errorf("attach to the tap %s: %w", name, err)
	}
	for _, set := range []struct {
		req uint
		id  uint32
	}{{unix.TUNSETOWNER, uid}, {unix.TUNSETGROUP, gid}} {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(set.req), uintptr(set.id)); errno != 0 {
			return fmt.Errorf("set the owner of the tap %s: %w", name, errno)
		}
	}
	return nil
}

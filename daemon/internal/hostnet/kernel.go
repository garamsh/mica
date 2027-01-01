package hostnet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// kernelView is which of the adapter's tables and chains the kernel holds.
type kernelView struct {
	inetTable bool
	// chains names the chains of the two tables, by table.
	netdev, inet []string
}

func view(c *nftables.Conn, table string) (kernelView, error) {
	var v kernelView
	tabs, err := c.ListTables()
	if err != nil {
		return v, fmt.Errorf("list tables: %w", err)
	}
	for _, t := range tabs {
		v.inetTable = v.inetTable || (t.Name == table && t.Family == nftables.TableFamilyINet)
	}
	chains, err := c.ListChains()
	if err != nil {
		return v, fmt.Errorf("list chains: %w", err)
	}
	for _, ch := range chains {
		switch {
		case ch.Table.Name != table:
		case ch.Table.Family == nftables.TableFamilyNetdev:
			v.netdev = append(v.netdev, ch.Name)
		case ch.Table.Family == nftables.TableFamilyINet:
			v.inet = append(v.inet, ch.Name)
		}
	}
	return v, nil
}

// apply makes the Machine's tap and rules, in the order of ADR 0012: the tap
// with its link down, the Machine's rules in one transaction, then the link
// up. A failure at any step removes what the steps before it made. Callers
// hold n.mu.
func (n *Network) apply(_ context.Context, m machineNet) error {
	t := n.names.tables()
	plan, err := t.plan(m)
	if err != nil {
		return err
	}
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	have, err := view(c, n.names.tap)
	if err != nil {
		return err
	}
	link, err := linkOf(m.tap)
	if err != nil {
		return err
	}
	switch committed := slices.Contains(have.netdev, m.tap) && slices.Contains(have.inet, egressChain(m.tap)); {
	case link != nil && committed:
		return nil
	case link != nil || committed:
		// A call that did not finish left part of it: start again.
		if err := n.withdrawMachine(m.id); err != nil {
			return fmt.Errorf("remove what an earlier call left: %w", err)
		}
		have, err = view(c, n.names.tap)
		if err != nil {
			return err
		}
	}

	if err := n.build(c, t, plan, have, m); err != nil {
		return errors.Join(err, n.withdrawMachine(m.id))
	}
	return nil
}

// replacePolicy makes the rules of the tap's egress and ingress chains those
// of the policy, in one transaction. Chains that are absent are an error: the
// Machine's network was never applied or was withdrawn, and there is nothing
// to replace.
func (n *Network) replacePolicy(_ context.Context, tap string, policy machine.NetworkPolicy) error {
	t := n.names.tables()
	eg := &nftables.Chain{Table: t.inet, Name: egressChain(tap)}
	in := &nftables.Chain{Table: t.inet, Name: ingressChain(tap)}
	plan := &machinePlan{}
	if err := plan.policyRules(t, eg, in, policy); err != nil {
		return err
	}
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	have, err := view(c, n.names.tap)
	if err != nil {
		return err
	}
	if !slices.Contains(have.inet, eg.Name) || !slices.Contains(have.inet, in.Name) {
		return fmt.Errorf("the tap %s has no policy chains to replace", tap)
	}
	c.FlushChain(eg)
	c.FlushChain(in)
	for _, r := range plan.rules {
		c.AddRule(r)
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("commit the policy of %s: %w", tap, err)
	}
	return nil
}

func (n *Network) build(c *nftables.Conn, t tables, plan *machinePlan, have kernelView, m machineNet) error {
	link, err := n.tapFor(m)
	if err != nil {
		return err
	}
	if have.inetTable {
		c.AddTable(t.netdev)
	} else {
		n.addBase(c, t)
	}
	plan.add(c)
	if err := c.Flush(); err != nil {
		return fmt.Errorf("commit the rules of %s: %w", m.tap, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("set %s up: %w", m.tap, err)
	}
	return route(link, m)
}

// tapFor is the Machine's tap with its link down: the tap of the slot the
// Machine took, renamed and given to its VMM user, or a new one. Callers hold
// n.mu.
func (n *Network) tapFor(m machineNet) (netlink.Link, error) {
	s, ok := n.taken[m.id]
	if !ok {
		return createTap(m)
	}
	link, err := linkOf(s.tap)
	if err != nil {
		return nil, err
	}
	if link == nil || link.Type() != "tuntap" {
		// The slot's tap is gone, so the Machine's addresses get a tap of
		// their own, which its Withdraw deletes.
		delete(n.taken, m.id)
		return createTap(m)
	}
	return adoptSlot(s, m)
}

// withdraw takes the tap down, removes the Machine's chains and the jumps to
// them in one transaction, and deletes the tap, or, for a slot's tap, returns
// it to the slot's state and returns the slot name it took. What is absent is
// skipped, and a failure of one step does not stop the others. Callers hold
// n.mu.
func (n *Network) withdraw(tap string) (string, error) {
	var errs []error
	link, err := linkOf(tap)
	if err != nil {
		errs = append(errs, err)
	}
	if link != nil && link.Type() != "tuntap" {
		// Not ours to delete, whatever it is called.
		errs = append(errs, fmt.Errorf("the device %s is a %s, not a tap", tap, link.Type()))
		link = nil
	}
	if link != nil {
		if err := netlink.LinkSetDown(link); err != nil {
			errs = append(errs, fmt.Errorf("set %s down: %w", tap, err))
		}
	}
	if err := n.removeRules(tap); err != nil {
		errs = append(errs, err)
	}
	if _, isSlot := slotAddrs(aliasOfLink(link)); isSlot && len(errs) == 0 {
		name, err := n.reslot(link)
		if err == nil {
			return name, nil
		}
		// A tap that cannot be made a slot again, one still attached
		// among them, is deleted as a tap made at Apply would be.
		slog.Warn("a network slot's tap could not be returned to the pool and is deleted", "tap", tap, "error", err)
	}
	if link != nil {
		if err := netlink.LinkDel(link); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", tap, err))
		}
	}
	return "", errors.Join(errs...)
}

// aliasOfLink is the link's alias, empty for no link.
func aliasOfLink(link netlink.Link) string {
	if link == nil {
		return ""
	}
	return link.Attrs().Alias
}

// removeRules deletes, in one transaction, the base-chain rules tagged with the
// tap and the Machine's chains.
func (n *Network) removeRules(tap string) error {
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	have, err := view(c, n.names.tap)
	if err != nil {
		return err
	}
	t := n.names.tables()
	for _, name := range []string{chainForward, chainInput, chainOutput, chainPostrouting} {
		if !slices.Contains(have.inet, name) {
			continue
		}
		base := t.inetChain(name)
		rules, err := c.GetRules(t.inet, base)
		if err != nil {
			return fmt.Errorf("list the rules of %s: %w", name, err)
		}
		for _, r := range rules {
			if string(r.UserData) != tap {
				continue
			}
			r.Table, r.Chain = t.inet, base
			if err := c.DelRule(r); err != nil {
				return fmt.Errorf("delete a rule of %s: %w", name, err)
			}
		}
	}
	drop := func(table *nftables.Table, held []string, name string) {
		if slices.Contains(held, name) {
			ch := &nftables.Chain{Table: table, Name: name}
			c.FlushChain(ch)
			c.DelChain(ch)
		}
	}
	drop(t.inet, have.inet, egressChain(tap))
	drop(t.inet, have.inet, ingressChain(tap))
	drop(t.netdev, have.netdev, tap)
	if err := c.Flush(); err != nil {
		return fmt.Errorf("remove the rules of %s: %w", tap, err)
	}
	return nil
}

// Reconcile implements machine.Network: it takes the identities of every
// Machine the inside holds, replaces micad's tables in one transaction with the
// rules their records describe, and deletes every tap that belongs to no
// Machine that may still have a VMM.
//
// A Machine that is Running or Paused is kept, and so is a Faulted one whose tap
// exists, since its VMM may still run; the tap of any other is stale. Any other
// state has no VMM: the lifecycle terminated the supervisors no record claimed
// before it called this, so a Created record's tap and rules go too. A Running
// or Paused Machine whose tap is gone is returned as lost, since no rules can
// protect a device that does not exist.
func (n *Network) Reconcile(_ context.Context, machines []machine.Machine) ([]machine.MachineID, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var lost []machine.MachineID
	err := n.reconcile(machines, &lost)
	return lost, err
}

func (n *Network) reconcile(machines []machine.Machine, lost *[]machine.MachineID) error {

	held := make(map[machine.MachineID]machine.NetworkIdentity)
	for _, m := range machines {
		if m.Network.MAC != "" {
			held[m.ID] = m.Network
		}
	}
	// What this daemon made under the default names, before it had a name of
	// its own, becomes its own first, so that it is found below.
	adopted := n.adoptLegacy(machines)
	taps, err := n.names.ours()
	if err != nil {
		return errors.Join(adopted, err)
	}
	if err := n.holdGatewayAddress(); err != nil {
		return errors.Join(adopted, err)
	}

	var errs []error
	if adopted != nil {
		errs = append(errs, adopted)
	}
	var plans []*machinePlan
	kept := make(map[string]bool)
	var keptNets []machineNet
	t := n.names.tables()
	for _, m := range machines {
		if _, ok := held[m.ID]; !ok {
			continue
		}
		tap := n.names.tapName(m.ID)
		_, exists := taps[tap]
		running := m.State == machine.StateRunning || m.State == machine.StatePaused
		switch {
		case !running && !(m.State == machine.StateFaulted && exists):
			continue
		case !exists:
			*lost = append(*lost, m.ID)
			continue
		}
		mn, err := n.machineNet(m.ID, m.Network, m.User, m.Policy)
		if err != nil {
			return err
		}
		plan, err := t.plan(mn)
		if err != nil {
			return fmt.Errorf("Machine %q: %w", m.ID, err)
		}
		plans = append(plans, plan)
		kept[tap] = true
		keptNets = append(keptNets, mn)
	}

	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	// Adding before deleting makes the replacement work whether or not the
	// tables exist, and all of it is one transaction.
	c.AddTable(t.netdev)
	c.AddTable(t.inet)
	c.DelTable(t.netdev)
	c.DelTable(t.inet)
	n.addBase(c, t)
	for _, p := range plans {
		p.add(c)
	}
	if err := c.Flush(); err != nil {
		return errors.Join(append(errs, fmt.Errorf("replace the tables: %w", err))...)
	}
	n.held = held
	n.free, n.taken = nil, make(map[machine.MachineID]slot)

	// The routes belong to the tap and outlive micad with it; making them again
	// from the records costs nothing and covers one that was removed.
	for _, mn := range keptNets {
		if err := routeRouted(taps[mn.tap], mn); err != nil {
			errs = append(errs, err)
		}
		if addrs, ok := slotAddrs(taps[mn.tap].Attrs().Alias); ok {
			n.taken[mn.id] = slot{tap: mn.tap, addrs: addrs}
		}
	}
	errs = append(errs, n.reconcileSlots(held)...)
	for name, link := range taps {
		if kept[name] {
			continue
		}
		if id, addrs, ok := n.slotHolder(link, held); ok {
			// The tap of a Machine that is not running, its rules gone with
			// the tables: it is the slot's again, still held by the Machine.
			if err := netlink.LinkSetDown(link); err != nil {
				errs = append(errs, fmt.Errorf("set %s down: %w", name, err))
				continue
			}
			next, err := n.reslot(link)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			n.taken[id] = slot{tap: next, addrs: addrs}
			continue
		}
		if err := deleteTap(link); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	// A pool that cannot be filled leaves Machines to the taps made at their
	// Apply, so it does not stop the node from serving.
	if err := n.fill(); err != nil {
		slog.Warn("the network slot pool could not be filled", "error", err)
	}
	return nil
}

// reconcileSlots takes the free slots' taps back: one whose addresses a Machine
// holds is that Machine's slot, one whose addresses are free goes back in the
// pool while it has room, and any other is deleted. Callers hold n.mu.
func (n *Network) reconcileSlots(held map[machine.MachineID]machine.NetworkIdentity) []error {
	slots, err := n.names.slotTaps()
	if err != nil {
		return []error{err}
	}
	var errs []error
	for name, link := range slots {
		if id, addrs, ok := n.slotHolder(link, held); ok {
			n.taken[id] = slot{tap: name, addrs: addrs}
			continue
		}
		addrs, ok := slotAddrs(link.Attrs().Alias)
		if ok && n.fits(addrs) && !heldAny(held, addrs) && len(n.free) < n.cfg.PoolSize {
			if link.Attrs().Flags&net.FlagUp != 0 {
				if err := netlink.LinkSetDown(link); err != nil {
					errs = append(errs, fmt.Errorf("set %s down: %w", name, err))
					continue
				}
			}
			n.free = append(n.free, slot{tap: name, addrs: addrs})
			continue
		}
		if err := netlink.LinkDel(link); err != nil {
			errs = append(errs, fmt.Errorf("delete the slot tap %s: %w", name, err))
		}
	}
	return errs
}

// slotHolder is the Machine whose addresses are exactly the slot's that the
// link's alias records, and those addresses.
func (n *Network) slotHolder(link netlink.Link, held map[machine.MachineID]machine.NetworkIdentity) (machine.MachineID, []netip.Addr, bool) {
	addrs, ok := slotAddrs(link.Attrs().Alias)
	if !ok {
		return "", nil, false
	}
	for id, identity := range held {
		if _, taken := n.taken[id]; !taken && sameAddrs(identity.Addresses, addrs) {
			return id, addrs, true
		}
	}
	return "", nil, false
}

// heldAny reports whether a Machine holds any of the addresses.
func heldAny(held map[machine.MachineID]machine.NetworkIdentity, addrs []netip.Addr) bool {
	for _, identity := range held {
		for _, a := range addrs {
			if slices.Contains(identity.Addresses, a) {
				return true
			}
		}
	}
	return false
}

// fits reports whether the addresses are one per family the node serves, each
// assignable from the node's prefix of its family and held by no free slot.
// Callers hold n.mu.
func (n *Network) fits(addrs []netip.Addr) bool {
	want := 0
	for _, p := range []netip.Prefix{n.cfg.IPv4Prefix, n.cfg.IPv6Prefix} {
		if p.IsValid() {
			want++
		}
	}
	if len(addrs) != want {
		return false
	}
	for _, a := range addrs {
		if _, err := n.checkRequested([]netip.Addr{a}); err != nil {
			return false
		}
		for _, s := range n.free {
			if slices.Contains(s.addrs, a) {
				return false
			}
		}
	}
	return true
}

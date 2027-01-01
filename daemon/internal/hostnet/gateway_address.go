package hostnet

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// gatewayAddressLabel marks the address holdGatewayAddress put on the loopback
// link as micad's, which every daemon of the node shares.
const gatewayAddressLabel = "lo:mica-gw"

// holdGatewayAddress makes the egress gateway's address one of the node's, so
// that what a Machine sends the gateway is delivered to its listeners: it puts
// it on the loopback link, unless a link that is no tap holds it, such as the
// node's own interface. A tap alone does not count, since it goes with its
// Machine. The address an earlier configuration named is taken off.
func (n *Network) holdGatewayAddress() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return fmt.Errorf("look up the loopback link: %w", err)
	}
	addrs, err := dump(func() ([]netlink.Addr, error) { return netlink.AddrList(nil, netlink.FAMILY_V4) })
	if err != nil {
		return fmt.Errorf("list the node's addresses: %w", err)
	}
	want := n.cfg.Gateway.Address
	holds := !want.IsValid()
	var errs []error
	for _, a := range addrs {
		held, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			continue
		}
		held = held.Unmap()
		if a.LinkIndex == lo.Attrs().Index && a.Label == gatewayAddressLabel {
			if held == want {
				holds = true
			} else if err := netlink.AddrDel(lo, &a); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
				errs = append(errs, fmt.Errorf("take the gateway's earlier address %s off lo: %w", held, err))
			}
			continue
		}
		if held != want {
			continue
		}
		link, err := netlink.LinkByIndex(a.LinkIndex)
		if err != nil {
			// A link that went meanwhile holds nothing.
			continue
		}
		if _, tap := link.(*netlink.Tuntap); !tap {
			holds = true
		}
	}
	if !holds {
		addr := &netlink.Addr{IPNet: hostNet(want), Label: gatewayAddressLabel, Scope: unix.RT_SCOPE_HOST}
		if err := netlink.AddrReplace(lo, addr); err != nil {
			errs = append(errs, fmt.Errorf("put the gateway's address %s on lo: %w", want, err))
		}
	}
	return errors.Join(errs...)
}

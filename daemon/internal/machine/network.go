package machine

import (
	"context"
	"errors"
	"net/netip"
)

// ErrNoFreeAddress is what Network.Allocate returns, wrapped, when a prefix the
// node serves has no address left. It holds nothing.
var ErrNoFreeAddress = errors.New("the prefix has no free address")

// NetworkIdentity is what micad assigns a Machine for its life: its guest MAC
// and one address per family the node serves.
type NetworkIdentity struct {
	MAC       string
	Addresses []netip.Addr
	// Gateways and Resolvers are what the guest is told besides its addresses.
	Gateways  []netip.Addr
	Resolvers []netip.Addr
	// RoutedPrefixes are the prefixes the Machine owns besides its addresses
	// (ADR 0061), as Allocate was given them.
	RoutedPrefixes []netip.Prefix
}

// guestNetwork is what a guest holding this identity is told.
func (n NetworkIdentity) guestNetwork() GuestNetwork {
	return GuestNetwork{Addresses: n.Addresses, Gateways: n.Gateways, Resolvers: n.Resolvers}
}

// Want is what a Machine asks of the network beside what the node chooses for
// it.
type Want struct {
	// MAC is the guest MAC to assign, which a Machine restored from a snapshot
	// keeps because its guest does; empty means choose one.
	MAC string
	// Addresses are the addresses the Machine is to have in place of the ones the
	// node would choose, at most one per family, already valid in form
	// (ValidateRequestedAddresses) (ADR 0069).
	Addresses []netip.Addr
}

// Network is the conversation with the node's network: addresses, a tap per
// Machine, and the enforcement of the Machine's policy at that tap.
type Network interface {
	// Allocate assigns the Machine's addresses and its MAC. The MAC and the
	// addresses that want names are the ones to assign; what it leaves out the
	// node chooses. An address of want that is outside the node's Machine prefix
	// of its family, or in a family the node does not serve, or is the prefix's
	// network or broadcast address, is an *Error of kind ErrInvalid, and one
	// that another Machine holds, or that is the gateway or a resolver, is one
	// of kind ErrConflict, each naming the address, and nothing is assigned. A
	// prefix with no free address is ErrNoFreeAddress, and nothing is assigned.
	// routed are the Machine's
	// routed prefixes (ADR 0061), already valid in form (ValidateRoutedPrefixes);
	// Allocate holds them with the addresses. A family the node does not serve
	// is an *Error of kind ErrInvalid, and a prefix that overlaps the node's
	// Machine prefix or an address or prefix another Machine holds is one of
	// kind ErrConflict, each naming the prefix, and nothing is assigned.
	Allocate(ctx context.Context, id MachineID, want Want, routed ...netip.Prefix) (NetworkIdentity, error)
	// Apply creates the Machine's tap if absent, owned by the Machine's VMM
	// user so that the VMM attaches without privilege (ADR 0011), and commits
	// the policy at it, fail-closed, returning the tap's name. Repeating it
	// changes nothing.
	Apply(ctx context.Context, id MachineID, user User, policy NetworkPolicy) (tap string, err error)
	// Replace makes the policy the one enforced at the Machine's tap, in one
	// step: a packet meets the old policy or the new one, never neither, and a
	// failure leaves the old one in force (ADR 0163). It is called only while
	// the Machine's tap exists, between Apply and Withdraw, and leaves the
	// connections the old policy opened as they are.
	Replace(ctx context.Context, id MachineID, policy NetworkPolicy) error
	// Withdraw removes the tap and its rules, keeping the addresses. It is
	// called once the Machine's VMM process has ended or never began.
	// Withdrawing a Machine with no tap succeeds.
	Withdraw(ctx context.Context, id MachineID) error
	// Release removes the tap if present and frees the addresses. Releasing a
	// Machine that holds nothing succeeds.
	Release(ctx context.Context, id MachineID) error
	// Reconcile is called once, when the lifecycle has its records back after
	// a restart and has settled the Machines that were running. It is given
	// every Machine. The node's network outlives micad, so it brings what the
	// node holds to what the records describe: it takes the addresses the
	// Machines hold, replaces the enforcement in one step with the policies of
	// the Machines that may still have a VMM, and removes what belongs to none.
	// It returns the Running or Paused Machines whose network it could not
	// restore, which the lifecycle Faults; an error means the node's network
	// could not be brought to the records at all.
	Reconcile(ctx context.Context, machines []Machine) (lost []MachineID, err error)
}

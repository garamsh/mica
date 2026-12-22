# ADR 0153: micad's network adapter keeps a pool of prepared taps, each with addresses of its own, renamed to a Machine's tap at Apply and back at Withdraw, amending ADR 0011 and ADR 0012

> Status: accepted
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2 decides a network slot pool: prepared taps, addresses and nftables entries, each slot with a source address of its own that the gateway keys on; item 17 puts it first in the fast-resume order. garamsh/mica#1087 places it in `daemon/internal/hostnet`, the network adapter, so the runtime API and its client are unchanged. [ADR 0011](./0011-each-machine-gets-a-routed-tap-and-addresses-micad-assigns.md) has a tap exist while its Machine's VMM process exists and deleted after it ends, named from the Machine's identifier so it is found again without a record; [ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md) commits a Machine's chains before its link comes up and removes them, then the tap, at the end. A slot outlives its Machines, so those rules need a reading for it. Left open: what a slot holds before a Machine takes it, how it becomes a Machine's tap, what is left of a Machine when it is given back, and how a restart finds the slots.

## Decision

1. **The pool's size is the node's `network.slot_pool`, zero by default.** It is at most the Machines the prefixes can address. The adapter fills the pool when it reconciles at start, after the tables; a pool that cannot be filled leaves Machines to taps made at their Apply and does not stop the node. Taking a slot starts a fill in the background until the pool is full again; the daemon stops it on the way out.
2. **A free slot is a tap with its link down, no VMM user's, holding the host's gateway addresses and one address per family the node serves.** The addresses are the slot's: no Machine is given them while the slot is free, and they are written in the tap's alias, `mica-slot` and the addresses, which moves with the device. A free slot's tap is named `mcas` and 11 hexadecimal digits, so the masquerade rule and reconciliation, which know a Machine's tap by `micad`, tell the two apart. The tables and their base chains are made with the pool, so taking a slot adds only the Machine's own chains.
3. **A Machine that asks for no address takes the first free slot at Allocate,** and its addresses are the slot's. A Machine that asks for an address a free slot holds gets it: that slot is deleted and the pool filled again. A Machine with an address of its own, or on an empty pool, gets a tap at Apply as before.
4. **At Apply the slot's tap becomes the Machine's, in ADR 0012's order:** renamed to the Machine's tap name while its link is down, given to the Machine's VMM user, the Machine's chains committed in one transaction, the link up, the routes added. The netdev chain is bound to the Machine's name, so no chain is made before the rename: a free slot carries no traffic because its link is down.
5. **At Withdraw the tap goes back to being the slot's, still held by the Machine:** link down, chains and the base chains' jumps removed in one transaction, owner back to root, every route the adapter added removed, the gateways put back, and the tap renamed to an unused slot name. ADR 0011's "deleted after the VMM has ended" becomes "deleted, or returned to its slot, after the VMM has ended". A tap that cannot be returned, one still attached among them, is deleted as before, and the Machine's addresses are then its alone, freed at its Release.
6. **At Release the slot goes back to the pool, first in line,** so the next Machine takes the same device and addresses. A pool that is then over its size lets go of its last slot.
7. **A restart finds the slots from the kernel and the records.** A slot's tap whose alias names exactly the addresses a Machine's record holds is that Machine's; a running Machine's tap with an alias is its slot under its own name; the tap of a Machine that is not running is returned to its slot. Any other slot tap whose addresses are free and fit the node's prefixes goes back in the pool while it has room, and the rest are deleted.
8. **The gateway keys on the slot's addresses** as on any Machine address: they are the Machine's, reported by Inspect, for as long as it holds the slot.

## Consequences

- A create that takes a slot skips making the tap, its addr_gen_mode, its gateway addresses, choosing addresses and making the tables; it still commits the Machine's chains and routes, which carry its MAC and policy.
- The Machines a prefix addresses are as many as before: a Machine takes a slot's addresses, and a fill that finds no free address stops until a slot is given back.
- A slot's address is reused by the next Machine, as `freeAddress` reused the lowest free address before.

## Signs the decision was wrong

- mica-bench shows no difference in a cold create between `slot_pool` zero and a full pool.
- A Machine is seen sending before its chains are committed, or on another Machine's chains, after a rename.

## Options considered

- **A slot's tap keeps its slot name and the Machine records it.** Rejected: it adds a field to the Machine's record, and every path that derives the tap from the Machine's identifier would read it instead.
- **A netdev chain made with the slot and kept across the rename.** Rejected: a netdev chain is bound to a device name, and moving a chain with a renamed device is not in the kernels micad supports.
- **Delete the tap at Withdraw and keep only the addresses.** Rejected: making the tap is the cost the pool exists to remove.

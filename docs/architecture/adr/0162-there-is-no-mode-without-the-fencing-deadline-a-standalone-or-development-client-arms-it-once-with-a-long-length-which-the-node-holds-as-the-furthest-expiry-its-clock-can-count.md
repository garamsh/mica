# ADR 0162: There is no mode without the fencing deadline; a standalone or development client arms it once with a long length, which the node holds as the furthest expiry its clock can count

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Start and Restore are refused while the node's fencing deadline is not armed (RA-155), so a Machine never runs where nothing can fence it ([ADR 0003](./0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md)). [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) made the node agent the client that renews it on a cluster. runtime-api.md left open whether a standalone or development node may run without a deadline (garamsh/mica#832). The length is already any positive duration (RA-151), but the node added it to the boot clock in 64-bit nanoseconds, so a length near the largest the wire carries wrapped to an expiry already passed.

Alternatives:

- **A node setting that turns the deadline off** — rejected. Every guarantee of §Fencing deadline (RA-155 to RA-160) would then hold or not by a setting a caller cannot see, the runtime API would carry a mode it reports and tests separately, and a production node left in development mode runs Machines that nothing fences.
- **A runtime-info field or call that asks for no deadline** — rejected for the same reason, and because it names a kind of client, which the API does not (RA-2).
- **Keep the deadline and let a client arm it for as long as it likes** — chosen.

## Decision

1. **micad has no mode without the fencing deadline.** Start and Restore stay refused while it is not armed, on every node.
2. **A client that does not fence arms it once with a long length**, a thousand years for instance. A length longer than the node's boot clock can count from the moment of receipt is held as the furthest expiry it can count, about 292 years after the host's boot, and the deadline is armed (RA-168). A later renewal with a greater number sets any length again, shorter included (RA-151).
3. **The node agent and mica-hostd stay the renewing clients** of a cluster node and a single host; this decision changes nothing of how they renew.

## Consequences

- RA-155 to RA-160 hold on every node, so the conformance test has one deadline to check, and `DeadlineLength` checks the long length.
- A standalone client makes one more call before its first start, and a host reboot unarms the deadline as it does for every client (RA-160), so it arms it again after one.
- A Machine started under a long deadline is not fenced in practice: a client that runs one on two nodes has chosen to.

## Signs the decision was wrong

- Development setups wrap the renewal in scripts that fail in ways an opt-out would not, or users ask for an opt-out to get past a refused start more than once.
- A client that needs fencing arms the long length by mistake, copied from a development setup, and runs a Machine twice.

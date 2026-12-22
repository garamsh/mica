# ADR 0130: the housekeeper disarms the no-space alarm of a member etcd no longer lists, amending ADR 0088 item 4

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#466. It amends item 4 of [ADR 0088](./0088-orch-compacts-defragments-and-bounds-its-etcd-by-a-share-of-the-data-disk-drops-events-by-age-removes-a-member-that-stays-out-for-it-to-rejoin-empty-and-init-grows-the-data-file-system-to-its-disk.md) by reference.

## Context

- **ADR 0088 item 4 disarms the no-space alarm of a member that answers**, once its database is under half the quota. It names no case for a member that is gone.
- **etcd keeps the alarm of a member it removed.** In etcd v3.6.16 the apply of `ConfChangeRemoveNode` (`server/etcdserver/server.go`, `applyConfChange`) removes the member and leaves the alarm store as it was, and `server/etcdserver/apply/uber_applier.go` caps the whole cluster while any `NOSPACE` alarm is listed, whichever member raised it.
- **Seen in the fleet test of a member out while the quota was spent** (#466): the member stopped had raised its own alarm; the leader removed it, defragmented and disarmed the two that remain, and writes went on failing with `database space exceeded` for more than three minutes, because the removed member's alarm was still listed and no pass would disarm it.

## Decision

1. **Every pass disarms a `NOSPACE` alarm whose member ID is not in the member list**, whatever the databases of the members that remain. No database of that member is left to free, so nothing the housekeeper waits for would ever clear it.
2. **Only `NOSPACE` is disarmed.** A `CORRUPT` alarm of a removed member also stays listed and holds the cluster, but it records a divergence of data, not a full disk: no pass can tell that the removal made it moot, and clearing it unseen would hide a corruption from the operator. It is left for the operator to disarm.
3. **A member that remains keeps its own rule.** Its alarm is disarmed only under half the quota, as item 4 says; if its database is still over, etcd raises its alarm again at its next write.
4. **The rest of item 4 stands.**

## Options considered

- **Disarm the removed member's alarm only once the members that remain are under half the quota.** It adds a condition with no effect: their own alarms already hold the cluster while they are over.
- **Disarm every alarm at the removal.** The removal is done by the member that leads, which may not be the one that raised an alarm, and a member's own alarm would then be cleared over its own database.

## Consequences

- A cluster whose removed member had raised the alarm takes writes again once the members that remain are under the line, as one whose remaining members raised it.
- The fleet test of a member out while the quota was spent asserts it: the two members take a write again after the removal.

## Signs the decision was wrong

- etcd begins to clear a removed member's alarm at the removal: the rule then does nothing, and can go.

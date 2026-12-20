# ADR 0139: a member frees its own database and disarms its no-space alarm while none leads, amending ADR 0088 item 4

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#501. It amends item 4 of [ADR 0088](./0088-orch-compacts-defragments-and-bounds-its-etcd-by-a-share-of-the-data-disk-drops-events-by-age-removes-a-member-that-stays-out-for-it-to-rejoin-empty-and-init-grows-the-data-file-system-to-its-disk.md) by reference.

## Context

- **ADR 0088 item 4 gives defragmentation and disarming to the leader's housekeeper.**
- **A leader is elected on a lease.** `concurrency.NewSession` grants one, and etcd v3.6.16 refuses a lease grant while any `NOSPACE` alarm is listed (`applierV3Capped` in `server/etcdserver/apply/apply.go`).
- **So an orch that restarts, or loses its term, while an alarm is armed leaves a cluster no member leads**, no housekeeper runs, and the cluster stays read-only until someone disarms it by hand.

## Decision

1. **While no key stands under the election's prefix, every member runs a pass of its own** at the housekeeping interval. The key is read without a lease. While a member campaigns or leads, the others do nothing, as before.
2. **A member defragments and disarms only itself**, by the rules and the 30-minute cooldown of [ADR 0131](./0131-the-housekeeper-defragments-an-armed-member-over-half-its-quota-whatever-it-counts-in-use-and-judges-an-armed-members-live-data-only-from-a-defragmentations-count-superseding-adr-0088-and-0104-in-part.md) and ADR 0088 item 4. It does so whether or not the others answer: the cluster already refuses writes.
3. **It disarms the alarm of a member etcd no longer lists** ([ADR 0130](./0130-the-housekeeper-disarms-the-no-space-alarm-of-a-member-etcd-no-longer-lists-amending-adr-0088-item-4.md)).
4. **It disarms the alarm of a listed member that has not answered it for the departure time**, so that a leader can be elected and remove that member. etcd raises the alarm again at that member's next write over the quota.
5. **Nothing is removed without a leader.** A removal keeps the fence of ADR 0071.

## Options considered

- **Let any member run the whole pass.** Several members would defragment one another at once, with no lease to order them.
- **Elect a leader without a lease while an alarm is armed.** It is a second election, with its own fencing, for one recovery.
- **Leave a member that is out armed.** A cluster of three whose armed member stays down would then need a person.

## Consequences

- Nothing orders the members, so every armed member may defragment at once, each itself. Each then answers nothing for the length of its copy, on a cluster that is read-only; no member is reset or removed by it.
- A member whose live data is half its quota or more stays armed, logs the error that names `etcdQuotaBytes`, and no leader is elected until the quota is raised and the control hosts are rebooted.
- During an upgrade, a member that runs an earlier build does not free itself; its alarm holds until it is upgraded.

## Signs the decision was wrong

- etcd grants a lease under the no-space alarm: the leader's pass then suffices.
- Two members defragmenting at once is seen to keep a cluster from its quorum.

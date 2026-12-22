# ADR 0141: a member that joins empty catches up with no backend quota and is defragmented and restarted before it serves

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#497. It adds to [ADR 0088](./0088-orch-compacts-defragments-and-bounds-its-etcd-by-a-share-of-the-data-disk-drops-events-by-age-removes-a-member-that-stays-out-for-it-to-rejoin-empty-and-init-grows-the-data-file-system-to-its-disk.md).

## Context

- **A member that joins empty applies every write the raft log it is sent holds.** etcd v3.6.16 drops log entries only after a snapshot, and takes one every 10000 entries by default.
- **A compaction frees pages later than it is applied**, so the replayed writes pile up past the quota. The member then raises its own `NOSPACE` alarm, and the cluster refuses writes.
- **The members that stayed hold far less**: they compacted and defragmented between the same writes.

## Decision

1. **A member that joins with no data runs first with no backend quota**, until etcd reports it ready, which is after it applied what the cluster had committed.
2. **It then defragments itself until its database is under `DefragHighWater` of the quota**, for 30 seconds at most, stops, and starts again under the quota.
3. **A file `<data directory>.catchup` marks this** from before the join until it is done, so a start after a crash does it too.

## Options considered

- **Lower `--snapshot-count` so the member receives a snapshot.** etcd counts entries, not bytes: any count that spares a small quota must be small enough to snapshot constantly, on every member, and the entries kept after a snapshot are replayed anyway.
- **Disarm after the fact** (ADR 0131). The alarm still refuses writes on the whole cluster until the housekeeper's next pass.
- **Give every start a larger quota.** The quota would stop bounding the database.

## Consequences

- A joining member's database can exceed the quota on disk while it catches up, by what the log holds.
- It restarts once before it serves. In a cluster of two voters the cluster has no quorum for that restart.
- A member whose live data does not fit under the high-water mark waits the 30 seconds and starts under the quota as it is.
- Members with data start as before, and an upgrade changes nothing for them.

## Signs the decision was wrong

- A rejoined member arms the alarm after it restarts under the quota.
- A join fails on a data disk the unbounded replay filled.

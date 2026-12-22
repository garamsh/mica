# ADR 0131: the housekeeper defragments an armed member over half its quota whatever it counts in use, and judges an armed member's live data only from a defragmentation's count, superseding ADR 0088 and 0104 in part

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#466. It supersedes, in [ADR 0088](./0088-orch-compacts-defragments-and-bounds-its-etcd-by-a-share-of-the-data-disk-drops-events-by-age-removes-a-member-that-stays-out-for-it-to-rejoin-empty-and-init-grows-the-data-file-system-to-its-disk.md) item 4, the condition that the live data of an armed member be under half the quota for it to be defragmented, and the judgment of a member's live data from any status; and, in [ADR 0104](./0104-the-housekeeper-defragments-a-database-at-eighty-percent-of-its-quota-with-a-tenth-of-the-file-free-in-place-of-an-eighth-of-the-quota-and-half-free-amending-adr-0088-item-4.md) item 2, the alarm's condition it keeps.

## Context

- **ADR 0088 item 4 defragments an armed member only while its live data is under half the quota**, as its status counts it (`DbSizeInUse`), and logs an error and reports, from the same count, a member whose live data is half the quota or more.
- **etcd counts the pages in use only as it begins a write transaction after a commit, and the pages a commit freed are pending then, not free.** In etcd v3.6.16 `begin` in `server/storage/backend/backend.go` sets `sizeInUse` to the file's size less bbolt's free pages, which leave out the pending ones, and the backend commits only while writes are pending. While the no-space alarm is armed etcd refuses every put, every transaction that puts and every lease grant (`applierV3Capped` in `server/etcdserver/apply/apply.go`), so after a compaction the count stays as of before it until a delete, which etcd still applies, or a defragmentation reaches the member, and the condition above refuses the defragmentation on that count.
- **Seen in the fleet test of the alarm being disarmed** (#466, 1 run in 5): the armed member counted 8,073,216 of an 8,388,608-byte quota in use for three minutes after the compactions; no pass defragmented it, each pass logged that its live data was over half the quota and told the operator to raise it, and the cluster stayed read-only.
- **Reproduced in process** with three embedded members, a quota of 8 MiB, transactions of sixty-four writes of 16 KiB until `database space exceeded`, and a compaction of that history, under the thousand revisions etcd deletes in one batch: the member that served the compaction then counts a few hundred KB to about 2 MB in use, and the others, an armed one among them, go on counting nearly all of the file in use with a few percent of it free, so `ShouldDefrag` does not fire either; the housekeeper of ADR 0088 leaves the alarm armed for as long as it is watched. A history of more revisions than the batch is compacted in several commits, each followed by a write that counts again, which is why the fleet case is one of few large writes.

## Decision

1. **A member whose no-space alarm is armed and whose database is at least half the quota is defragmented**, whatever its status counts in use, one member at a time and only while every member answers, as ADR 0088 item 4 says of a defragmentation. The alarm is then disarmed by the database's size, read again, as item 4 says.
2. **The live data of an armed member is judged only from the status read after a defragmentation in the same pass**, which counts it again. A pass that defragments no armed member, as while a member is out, logs and reports nothing about it. A member whose alarm is not armed is judged from its status as before: its writes keep the count current.
3. **A member is defragmented for its armed alarm alone at most once in 30 minutes** (`armedDefragCooldown`), counted by the leader in its term from a defragmentation that succeeds; a failed one is retried at the next pass. A defragmentation `ShouldDefrag` calls for is not held back. A member whose live data is really over half the quota stays armed after it, and a second one frees nothing.
4. **`ShouldDefrag`, ADR 0104 item 1, stands**, for a member whose alarm is not armed, and so does the rest of ADR 0088 item 4.

## Options considered

- **Write to the cluster to have etcd count again.** The alarm refuses the write that would.
- **Judge the free pages from the database size alone.** It cannot tell a history the compaction freed from live data, which only a recount does; a defragmentation is that recount and the one thing that frees the pages.
- **Defragment again only once the database has grown.** An armed member takes no write, so it never grows, and a compaction that frees pages after the defragmentation would then wait for ever; a clock retries it.
- **Defragment at every pass, as the first draft did.** A member whose data is over the line is rewritten and blocked, each pass, for as long as the alarm is armed.
- **Wait for the periodic compaction's next commit.** No commit follows while the alarm is armed, which is the case to be cleared.

## Consequences

- A cluster whose history filled the quota is defragmented and takes writes again in the first pass after the compaction, as one whose count was current.
- A member whose live data is truly over half the quota is defragmented once in 30 minutes while its alarm is armed, not in every pass. A defragmentation rewrites the whole database and blocks that member's reads and writes for as long as it takes, up to `defragTimeout` (5 minutes), so reads through the member pause too, though the cluster is read-only; that pause is repeated every 30 minutes, until the operator raises the quota. Its error log, and its report, come from the count a defragmentation made, so in the passes between they say nothing: the report is made once per term anyway.
- A compaction that frees pages within 30 minutes of a defragmentation that freed nothing is defragmented, and the alarm disarmed, at the next pass after the 30 minutes.
- `TestHousekeeper_DisarmsTheNoSpaceAlarmOnceAHistoryThatFilledTheQuotaIsCompactedWithNoFurtherWrite` holds the in-process repro, and the fleet test of the alarm being disarmed asserts it on the product.

## Signs the decision was wrong

- etcd begins to count the pages a compaction frees at its own commit: the armed condition then has the count it needed, and the defragmentation of a member whose live data is over the line can stop.
- The defragmentation of every pass of a full member is felt in a large quota: the pass then defragments an armed member only once per compaction, which it learns from the revision etcd compacted to.

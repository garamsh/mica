# ADR 0117: orch appends the records of each host's egress gateway to its callers' event logs as use events, with a bound of their own and the cursor in the same transaction, amending ADR 0104 item 10

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-14

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1031, second of its two pull requests. [ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mica-egress-opens-it-amending-adr-0081-item-6.md) item 10 decides that orch reads each host's use records after a cursor and appends them to the caller's log as Machine events of a new type, with a bound of their own, and that single-host hostd appends them to its own log. The first pull request built the records, hostd's numbered ledger and `GET /v1/egress/records?after=N`. What item 10 leaves open is the names of the events, where orch keeps its cursor, what the bound is, and what orch does when the host dropped records it had not read. hostd keeps at most 20000 records and drops the oldest past that.

Candidates weighed for the bound:

- **Use events in the same keys as the status events, trimmed by their own count.** The log's trim counts every key under the caller's prefix, so the count of one kind cannot be told from the other without reading every value.
- **Use events under a prefix of their own, read with the status events** — chosen. Each prefix has its own count, age bound and floor, and a read merges the two by revision.

## Decision

1. **The events are `machine.secret-use`, `machine.seal-failure`, `machine.llm-usage` and `machine.llm-limit`, spec release 13.** Each names the Machine, its id and its status as it was when the event was logged, and carries the fields of its record: the secret, and by type the host and minute and count, the reason, the model, the tokens, the limit and when. None carries a value, a sealed value, a placeholder, a header, a path or a query. `machines/v1alpha1` conformance requirement MA-66 records it.
2. **A caller's use events have a bound of their own: 20000 and 7 days,** apart from the 20000 and 7 days of its other events, so one kind never pushes the other out. A cursor older than the newest event either bound dropped is 410 `cursor-expired`, since the log no longer holds what followed it. Single-host hostd bounds its own log the same way and keeps a floor for it.
3. **Orch keeps one cursor per host, the id of the host's ledger and the sequence of the last record appended in it,** under `/naru/orch/egress-record-cursors/<host>`, and writes it in the transaction that appends the events of the records up to it, which holds only while the cursor is still the one read. A lost answer, a failed write or another leader changes nothing a later read does not repeat, and a record is appended once. The records are appended 100 at a time, below etcd's 128 operations in a transaction. Single-host hostd keeps its cursor in its records file and writes it with the events.
4. **A host's ledger has an id, made when its file is first made, which `GET /v1/egress/records` answers with the records.** The request carries the id of the ledger the reader holds, and the host forgets records up to `after` only for its own id; for another it answers every record it holds. A host whose file was lost makes another ledger, which numbers from 1. When the id answered is not the cursor's, orch reads those from the start, logs and appends the same fleet event with the old and the new id, and moves the cursor to the new ledger; what the old ledger still held is unknown. Single-host hostd does the same with the id in its records file.
5. **A gap is reported, not hidden.** When the first record a host answers has a sequence past the cursor by more than one, the host dropped that many records before orch read them. Orch logs it at warning level and appends a fleet event `machine.egress-records-lost` with the host and how many. Single-host hostd logs it.
6. **A record of a Machine the store does not hold is dropped,** and the cursor moves past it: its Machine was deleted, and there is no log to put it in.

## Consequences

- A host that orch cannot reach for longer than the ledger holds 20000 records loses the oldest of them, and the gap shows in the fleet's log and in orch's.
- `GET .../events` reads two key ranges and merges them, so a read costs one more range.
- The Machine API's event types are no longer two: a client that does not skip a type it does not know breaks on release 13, as the release's rule for each addition already says.
- Item 10's text stands; this ADR amends it where it was open.

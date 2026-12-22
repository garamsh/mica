# ADR 0164: The node holds the latest 1024 events of its current run and reports the figure in runtime info, and remembers a request ID as long as its object and the latest 1024 failed attempts that left none

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

runtime-api.md left open how long events are kept and how long request IDs are kept (garamsh/mica#832). The daemon held the latest 1024 events in memory, emptied at each start, and a client could not learn the figure. A request ID of a created object is remembered while the object exists (RA-14) and forgotten at its delete. A failed Create Machine or Restore leaves no Machine, but its record stays under its identifier so a repeat returns the same failure; nothing ever removed one, so a client that kept failing under new identifiers grew the node's records without bound.

Alternatives:

- **Keep events for a time, or on disk across a restart** — rejected. Events are not the source of truth (RA-98): a client that lost some lists again, so a durable log buys a client nothing a list does not, and costs a write per event.
- **Bound failed attempts by age** — rejected. An age needs a clock the client and the node agree on and a sweep; a count is checked where a failure is recorded.
- **Forget a failed attempt at once** — rejected. A client that lost the answer of a failed create would repeat it and create, which RA-14 exists to prevent.

## Decision

1. **The node holds the latest 1024 events of its current run** and reports the figure as `event_retention` in runtime info (release 3, RA-165). A stream resumed after any of the latest `event_retention` sequences is served without "resync required", unless it reads too slowly (RA-99). The log stays in memory and starts empty at each start.
2. **A request ID that created an object is remembered for as long as the object exists** and forgotten when it is deleted (RA-14 as it stands).
3. **The node remembers the latest 1024 failed attempts that left no Machine** (a Create Machine or a Restore that failed) under their identifiers and request IDs (RA-166). When a failure would make more, the earliest recorded is forgotten, in the State Store and in memory, so a repeat of it is a new attempt. Each record carries when it failed, and one written before that was kept counts as the earliest. A Machine that exists is never among them.

## Consequences

- runtimeapitest's `EventRetention` scenario checks the figure and that a stream within it is served; `runtimeapifake` holds the same 1024 events, or as many as `WithEventRetention` says, and resyncs a stream behind them.
- A client that repeats a failed create after 1024 later failures creates the Machine instead of reading the failure, which it would have read back by Inspect anyway.
- The figures are constants of the daemon; a node that needs others is a later configuration field.

## Signs the decision was wrong

- Clients resync often on busy nodes, because 1024 events pass faster than a reconnect.
- A client counts on a failed attempt being remembered longer than 1024 failures, and creates a Machine it believed had failed.

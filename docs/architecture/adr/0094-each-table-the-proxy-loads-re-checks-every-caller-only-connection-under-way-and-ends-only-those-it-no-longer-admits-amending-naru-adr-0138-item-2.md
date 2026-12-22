# ADR 0094: Each table the proxy loads re-checks every caller-only connection under way and ends only those it no longer admits, amending naru ADR 0138 item 2

> Status: retired by PR #1250: mica-proxy was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #931. It adds to item 2 of [naru ADR 0138](../naru/adr/0138-a-service-can-be-caller-only-and-naru-proxy-then-forwards-it-only-for-the-machines-callers-certificate-adding-to-adr-0112.md), whose body is not edited, and settles the question its first erratum (2026-12-11) left open. The choice of what to do is cupa's, posted on #931 on 2026-12-11 from the options of #905 (comment 7619335206): re-check each open caller-only connection when the table changes and close only those that no longer pass. How the proxy tracks and re-checks them is decided here.

## Context

- **What ADR 0138 checks.** A caller-only name's handshake requires the caller's certificate, and each `http` request is checked again by its own route and the table in force, so a request that starts after a revocation is refused.
- **What it does not.** A `tcp` service's stream is checked at its handshake only (`proxy/internal/proxy/stream.go`, `Server.stream`), and an upgraded HTTP connection and a response still being sent only by the request that started them (`proxy/internal/proxy/forward.go`, `Server.ServeHTTP`). A revoked caller whose connection keeps carrying data keeps it until one side closes it (naru ADR 0138, erratum of 2026-12-11).
- **What changes the answer.** A table carries the authorities, the revoked serials and callers, and each route's caller. Orch pushes the whole table on each write to the Machines or aliases and every `--network-interval` at the same revision too, and the revocation list is read beside the store, so a table of the same revision can carry a new list (`docs/architecture/naru/proxy.md`, §Routes).
- **The options of #905.** Keep the connections (1), re-check them and close those that fail (2), or close every caller-only connection at each table (3). 1 leaves a revoked caller its connection, against item 2's intent; 3 cuts every healthy connection at each push.

## Decision

**Each time the proxy loads a table, it checks every caller-only connection under way against that table as it would check a new one, and ends those that fail; a connection joins the set it re-checks under the same lock as the re-check, checked against the table in force when it joins.**

1. **What is tracked.** A caller-only connection under way, in the proxy's memory:
   - a `tcp` service's stream, from after its handshake until it ends;
   - an `http` request to a caller-only route, from its check until it is answered, a response still being sent and an upgraded connection (a WebSocket) included until they end.

   Each entry holds the name it was routed by, the certificate chain the handshake verified, and how to end it. An `http` connection between requests is not tracked: its next request is checked anyway, and cutting it would also cut the requests it carries for other names.
2. **When.** At each table the proxy loads, a push of the same revision included, since the revocation list can change without the revision. Nothing else re-checks: no timer, and a table that expires ends nothing it did not end before (ADR 0112 item 5 refuses new connections and requests then).
3. **The check.** The one a new connection or request meets, against the table loaded:
   - the name still has a route, else it fails: the Machine is gone, or its route was left out because orch or hostd could not give the proxy the trust to check it (ADR 0138 item 4);
   - a route that is no longer caller-only passes, as it does for any client;
   - otherwise the certificate verifies, at the time of the check, against the table's caller authorities for client authentication, is not on the revocation list by serial or by caller, and has the caller role and the route's caller's name.

   A new `http` request meets the same check, so a request whose certificate the table's authorities no longer issue is refused 403, where until now only its revocation was checked again.
4. **No gap between a table and the check.** One lock guards the set. A load stores the table, then takes the lock and re-checks the set; a connection takes the lock, checks itself against the table in force at that moment, not the one its handshake used, and joins the set or ends. Either it joined before the re-check, which then checks it, or it joins after the table was stored and is checked against it, so every connection is checked against every table loaded after its handshake. Loads are already one at a time.
5. **What a cut caller sees.** The proxy logs each cut with the name, the client's address and why.
   - A `tcp` stream: its connection is reset, a TCP RST with no TLS `close_notify`, and the connection to the Machine closed with it, so the client reads a cut and not the end of the stream, which a `tcp` service has no other way to tell apart. A close alone would not do: Go's TLS client takes a close without `close_notify` at a record boundary as the end of the stream (go1.27.4, `crypto/tls/conn.go`, `readRecordOrCCS`).
   - An `http` request not yet answered: 403, as a new request refused.
   - A response being sent: aborted as Go's `net/http` aborts a handler, which resets the HTTP/2 stream or closes the HTTP/1.1 connection.
   - An upgraded connection: closed, and the connection to the Machine with it, with no WebSocket close frame.

Not taken: a timer that re-checks between tables, which would catch only a certificate that expires between them, since the trust and the routes come only with a table; tracking `http` connections between requests, which their next request already covers; closing a connection whose route moved to another address, which is not a question of trust.

## Consequences

- A revocation, a route's new caller, an authority orch stops trusting, or a caller-only route left out of the table ends the caller-only connections it no longer admits within one push of the change. A caller whose certificate expires during a connection is cut at the next table after it expires.
- A table whose caller-only routes orch or hostd left out, because the revocation list or the authorities could not be read, cuts every caller-only connection of those names, healthy ones included: they are refused rather than served unchecked, as new ones already are.
- The proxy holds one entry per caller-only connection or request under way, at most its connection limit's worth, and each table verifies each entry's chain again while the lock holds new connections back from joining.
- naru ADR 0138's erratum of 2026-12-11 on open connections describes the proxy before this decision.

## Signs the decision was wrong

Healthy caller-only connections are cut often because tables arrive without their routes. A re-check holds new connections back long enough to be seen at the proxy's load. A revoked caller keeps a connection open past the next table, through a kind of connection this does not track.

# ADR 0138: A service can be caller-only, and naru-proxy then forwards it only for the Machine's caller's certificate

> Status: retired by PR #1250: mica-proxy was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#419. It adds to [ADR 0112](./0112-a-machine-is-reached-by-a-stable-name-through-naru-proxy-which-terminates-tls-reads-the-routes-orch-pushes-to-its-host-and-forwards-over-the-mesh-amending-adr-0085-items-3-5-and-6.md), whose body is not edited.

## Context

naru-proxy forwarded every connection that named a route, so a Machine's port was reached by whoever reached the proxy, and a service that held no check of its own was open. A caller already authenticates to orch with a client certificate the signer issues, and a Machine already records the caller that created it ([ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md)).

## Decision

1. **A service takes `callerOnly`.** The routes of such a service, its stable names and its aliases, name the Machine's caller. The default is unchanged: a service without it is forwarded for any client.
2. **The proxy authenticates the caller by mutual TLS.** A handshake for a caller-only name requires a client certificate that verifies against the authorities orch trusts for clients, has the caller role and that caller's name, and is not on the revocation list. Each `http` request is checked again by its own route and the table in force, so a reused connection and a revocation are both caught: no verified certificate is 421, and one that is not the caller's, or revoked, is 403.
3. **orch gives the proxy what it checks against.** The routes table carries the authorities and the revoked serials and callers. A table whose caller-only routes have none, or authorities that hold no certificate, has those routes dropped.
4. **A caller-only route is left out rather than served openly.** hostd reports `callerRoutes` with its proxy's status, and orch sends a caller-only route only to a host that reports it, and only while it can read the revocation list and the authorities. A host that lacks either the field or the report gets the table without those routes, so their names are refused there.

Not taken: a bearer token checked by the proxy, which a `tcp` service cannot carry and which adds a secret to issue, store and revoke; the Machine's owner passed to the guest in a header, which leaves the check to each service.

## Consequences

A client of a caller-only service presents its caller certificate, so a browser or a library that cannot is refused. A revocation takes effect at the proxy with the next push, and a proxy cut off from orch keeps its last list until its table expires. An orch that does not know `callerOnly` refuses it in a request, but reads a Machine already stored with it as open and drops the field from a record it rewrites, so it is set only once every orch member runs a release with it, and a rollback below that release reopens the services that have it. The Machine API takes the field as spec release 2.

## Signs the decision was wrong

Services need to admit another party than the creating caller. Clients cannot present certificates. Caller-only names go missing often because orch cannot read the revocation list.

## Errata

- 2026-12-11 (#905): **a revocation does not end a connection already open.** Consequences say a revocation takes effect at the proxy with the next push. It reaches each handshake and each `http` request that starts after the proxy loads that table, as item 2 has it, and nothing already under way.
  - A `tcp` service's stream is checked at its handshake only (`proxy/internal/proxy/stream.go`, `Server.stream`), and an upgraded HTTP connection, a WebSocket among them, only by the request that upgraded it (`proxy/internal/proxy/forward.go`, `Server.ServeHTTP`). A response still being sent is not stopped either.
  - Such a connection lasts until one side closes it, or until it has carried nothing in either direction for 5 minutes, the proxy's idle limit (`proxy/internal/proxy/proxy.go`, `idleTimeout`). A revoked caller whose connection keeps carrying data keeps it.
  - Whether the proxy cuts these connections when a table revokes their caller is put to the owner on #905; until it is decided, the proxy does not.
- 2026-12-11 (#905): **a rollback of the proxy reopens caller-only services too, not only a rollback of orch.** Consequences name the orch rollback alone. A proxy of a release before this decision reads the routes file with `json.Unmarshal`, which ignores the fields it does not know (`proxy/internal/proxy/table.go` at commit 9fcbd45bcb446cf946be345bd8fe0a43ac80bdd6, the parent of commit 54f6dbe50a9235b0473a057502b2fb7706011f36, which garamsh/naru#524 merged). Rolled back on a host whose `routes.json` a later hostd wrote, it loads the caller-only routes without `caller` and forwards them for any client that reaches it.
  - That lasts until hostd writes it a table again, which under orch is the next push, within one `--network-interval`, since a hostd of that release reports no `callerRoutes` (`lib/hostapi` at the same commit) and is sent no caller-only route; or, while orch is away, until the table is older than `--route-max-age`.
  - Refusing a routes file with unknown fields in this release would not prevent it, since the proxy that reads the file is the earlier one.

# ADR 0205: A call the shim forwards waits up to thirty seconds for the node agent to be reachable before it fails Unavailable, amending ADR 0201

> Status: proposed
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

While `mvm-node` restarts, its shim API socket `/run/mvmd/node/shim.sock` is gone for a few seconds, and a call the shim forwards in that window failed at once. `kubectl exec` answered `exec: unavailable: connection error: ... dial unix /run/mvmd/node/shim.sock: connect: no such file or directory`. It was seen on the Debian rehearsal node (#1119, record 3) and on garam-dev during the dev.19 rollout, where a bot's first exec failed at 09:59:30Z and the retry 5 seconds later worked. A caller such as garam's connector then fails a bot's turn for an upgrade it should not notice. The VMs survive the restart ([ADR 0200](./0200-the-clients-own-tcp-connection-from-the-node-to-a-machine-marked-with-the-runtimes-client-mark-is-admitted-ahead-of-the-machines-ingress-policy-amending-adr-0012.md), [ADR 0201](./0201-mvm-node-waits-for-its-handlers-sockets-closes-the-shims-open-calls-five-seconds-into-its-stop-and-writes-on-the-node-whether-its-shim-outlasts-a-restart.md)); only the call fails. Only `Wait` asked again until now ([ADR 0197](./0197-the-shims-wait-asks-the-node-agent-again-while-it-cannot-be-reached-so-a-node-agent-restart-is-not-taken-for-the-exit-of-every-process-amending-adr-0154-item-3.md)).

## Decision

1. **Every call the shim forwards waits for the node agent to be reachable.** A call made while the socket is missing or refuses the connection waits for the connection to be ready instead of failing. This is gRPC's wait-for-ready, with the wait bounded as item 2 says; it is kept in the shim's client, so every forwarded call has it and none names it.
2. **The wait is bounded by the call's context and by `forward.ReachBound`, 30 seconds.** After the bound the call fails `Unavailable` as before. The bound is on the wait for the node agent, not on the call: a call the node agent has taken, a `Wait` among them, runs as long as its context lives. A call whose connection is lost in flight, with no answer from the node agent, waits again and is sent again.
3. **An answer the node agent gives is passed on at once.** A status from the server (`NOT_FOUND`, `FAILED_PRECONDITION` and the rest) never waits; only "cannot reach it" does.

## What this amends

- [ADR 0201](./0201-mvm-node-waits-for-its-handlers-sockets-closes-the-shims-open-calls-five-seconds-into-its-stop-and-writes-on-the-node-whether-its-shim-outlasts-a-restart.md) item 2: the shim's outage that a stop of the node agent causes no longer fails the calls made during it, within `ReachBound`.

## Consequences

- A rollout of `mvm-node` is not seen by a caller whose call falls in the few seconds the socket is gone; it is slower by that wait.
- A node agent that stays away holds each forwarded call for `ReachBound`, or for its caller's context if that ends sooner, before `Unavailable`.
- A call the node agent took and lost to a restart is sent again, so a mutating call it had already carried out answers `ALREADY_EXISTS` or `NOT_FOUND` on the second send; containerd meets the same answer when it retries such a call itself.

## Signs the decision was wrong

- A caller sees `Unavailable` for a node agent restart that took less than `ReachBound`.
- A node agent that is down holds containerd's calls long enough to starve its other work.

# ADR 0207: The shim API client retries a lost connection at most about a second apart, amending ADR 0205

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0205](./0205-a-call-the-shim-forwards-waits-up-to-thirty-seconds-for-the-node-agent-to-be-reachable-before-it-fails-unavailable-amending-adr-0201.md) has a forwarded call wait for the connection to the node agent to be ready. When that connection is retried was left to grpc-go 1.86.0, whose default backoff (`backoff.DefaultConfig`) starts at 1 second, grows by 1.6 times with 20 percent jitter and stops growing at 120 seconds. The longer the node agent is away, the longer after its return the next retry comes, and a call waits that long too, or fails `Unavailable` at its bound although the socket is back.

On garam-dev during the v0.1.0-dev.23 rollout, on nodes whose shim was v0.1.0-dev.17 and so did not yet wait, containerd logged `dial unix /run/mica/node/shim.sock: connect: no such file or directory` for 30 to 40 seconds per node, 12 to 19 seconds of it after the new node agent had opened the socket (bot-3: socket back 02:23:23Z, last error 02:23:41Z).

## Decision

1. **`shimapi.Dial` sets the connection's backoff: 100 milliseconds base and 1 second at most**, with grpc-go's default multiplier and jitter, so a gap is at most about 1.2 seconds. The time one attempt may take stays grpc-go's default, 20 seconds.

## Rejected alternative

- **Reset the backoff from the shim's wait** (`ClientConn.ResetConnectBackoff`). Every waiting call would drive the retries, so their rate would follow the number of calls, and a client of `shimapi.Dial` that does not wait through `shim/internal/forward` would keep the default.

## What this amends

- [ADR 0205](./0205-a-call-the-shim-forwards-waits-up-to-thirty-seconds-for-the-node-agent-to-be-reachable-before-it-fails-unavailable-amending-adr-0201.md): its wait now ends soon after the socket is back. `ReachBound` and its item 3, a call is sent once, are unchanged.

## Consequences

- While the node agent is away, a shim with a call waiting tries the local socket about once a second.
- A shim built before this decision keeps grpc-go's default until it is upgraded.

## Signs the decision was wrong

- A call is answered more than a few seconds after the node agent's socket is back.
- The shims' retries show in a node's CPU use while its node agent is down.

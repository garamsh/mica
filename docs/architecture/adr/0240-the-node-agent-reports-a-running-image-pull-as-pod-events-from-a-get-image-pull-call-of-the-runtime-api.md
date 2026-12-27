# ADR 0240: the node agent reports a running image pull as Pod events, from a Get image pull call of the runtime API

> Status: accepted
> Date: 2026-12-27

## Context

A first start of a new image can outlast the kubelet's bound on one runtime request (2 minutes by default). The Pod then shows `context canceled` and nothing that says a pull is running, although `micad` runs the pull to its end and a later attempt joins it ([ADR 0007](./0007-the-node-image-cache-is-an-oci-image-layout-published-by-one-index-swap.md), garamsh/mica#1449). The node agent, which speaks for the Pod, waits on one Pull image call and cannot see how far it is.

Alternatives: an event of the node agent's own that says only that a pull runs and for how long, which needs nothing of the runtime API but leaves a reader unable to tell a slow pull from a stuck one; Pull image turned into a stream of progress, which changes an operation's shape and so needs a new version of the API; and the events `micad` streams, which are about Machines and would tell a client that joins late nothing until the next one.

## Decision

The runtime API gets **Get image pull** (release 19): by digest, it answers how many of the image's layer bytes the running pull has read and how many its manifest names, and nothing when the node runs no pull of the digest. While its own Pull image call runs, the node agent records an event of reason `PullingImage` on the Pod after 5 seconds, again 30 seconds later, and then after twice the wait each time up to 5 minutes, naming the image and, from a node of release 19, how far it is. An attempt that ends before its pull does records a warning that a pull running on the node goes on, unless the Pod is gone, and returns that as its error.

## Consequences

- A reader of the Pod's events sees what a start waits for. The kubelet's own error for an expired request is made on its side and can stay `context canceled`; the event is what says more.
- The node agent can write Pod events it already holds the RBAC for; each report of a pull adds one call to `micad` and one event to the API server, nine of each for a pull of 30 minutes.
- A node of an earlier release is reported without how far.
- Get image pull asks by digest and reports no repository and no credential.

## Signs the decision was wrong

- Pods still show only `context canceled` to the people who read them, so the event is not where they look.
- A client needs the pull's progress more often than a poll gives it, or without knowing the digest.

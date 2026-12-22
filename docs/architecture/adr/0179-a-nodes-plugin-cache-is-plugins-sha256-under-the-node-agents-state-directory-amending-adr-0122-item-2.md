# ADR 0179: A node's plugin cache is plugins/sha256 under the node agent's state directory, amending ADR 0122 item 2

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 2 puts the one copy of each plugin blob at `/var/lib/mica/plugins/sha256/<digest>`. The node agent that pulls them (garamsh/mica#1124) runs in the chart's DaemonSet, whose Pod mounts the node's `node.stateDir` at the same path and nothing at `/var/lib/mica` (#1231); the node agent keeps its records at `<node.stateDir>/mica-node/state.json` (`--state`). The lead decided on PR #1236 that the cache follows the node agent's state.

## Decision

1. **A node's plugin cache is the directory `plugins` beside the node agent's records**, the directory of `--state`: each blob at `plugins/sha256/<hex>`, read-only, which with the chart is `<node.stateDir>/mica-node/plugins/sha256/<hex>`. Everything else ADR 0122 item 2 decides stands.

## Consequences

- The cache lives and is removed with the node agent's state, on the path the chart already mounts, and needs no mount of its own.
- A handler's micad that attaches a blob (garamsh/mica#1237) is given a path under the node agent's state directory, not under its own.

## Signs the decision was wrong

- A handler's micad cannot open a blob there, for its confinement or a mount, and the cache has to move to a path both see.

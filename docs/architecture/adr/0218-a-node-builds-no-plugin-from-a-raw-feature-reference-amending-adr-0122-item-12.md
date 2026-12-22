# ADR 0218: A node builds no plugin from a raw Feature reference, amending ADR 0122 item 12

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 12 leaves building from a raw Feature reference on demand, on the node, to the next version.
- garamsh/mica#1132 was closed as not to be done: building on a node runs unverified install scripts on every node, the result is unsigned, and it may differ from node to node.
- The same result is had by building once with `mica plugin build` and signing and publishing with `mica plugin push --sign-key`.

## Decision

1. **A node does not build a plugin from a raw Feature reference.** A caller names built plugins.

## What this amends

- ADR 0122 item 12: the next version's build on a node is withdrawn.

## Consequences

- A user of a Feature that no release builds runs two commands before a workspace can name it.
- It is reopened if a use appears that building once and publishing cannot serve.

## Signs the decision was wrong

- A caller needs a plugin that is different for each node, or one that cannot be built before the workspace exists.

## Options considered

- **Build on the node on demand.** Unverified scripts on every node, an unsigned result, and nodes that differ.

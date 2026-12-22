# ADR 0191: mica-controller releases a deleted node's SandboxSnapshots, amending ADR 0169

> Status: accepted
> Date: 2026-12-20

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0169](./0169-a-sandboxsnapshot-is-taken-and-deleted-by-the-node-agent-that-runs-its-sandbox-held-by-a-finalizer-and-a-sandbox-annotated-with-one-of-its-own-namespace-is-restored-on-that-node.md) item 4 has the node named in a SandboxSnapshot's status delete its snapshot and only then take the finalizer off. Once the cluster no longer holds that node, no node agent ever will, and a delete of the SandboxSnapshot waits forever; its snapshot went with the node. garamsh/mica#1271 let any node agent take the finalizer off such a SandboxSnapshot, which has a node agent change another node's object, against least privilege and NodeRestriction. garamsh/mica#1279 moves the release to `mica-controller`.

## Decision

1. **mica-controller releases it.** `mica-controller` watches SandboxSnapshots, and Nodes by their metadata alone. A SandboxSnapshot being deleted that still carries `mica.garam.sh/snapshot` and whose status names a Node the cluster does not hold has the finalizer taken off, and the event `NodeGone` is recorded on it. A Node's deletion looks again at the SandboxSnapshots its name is in the status of.
2. **A node agent changes no other node's SandboxSnapshot.** It deletes and lets go only one whose status names its own node, or none.
3. **Permissions.** `mica-controller`'s ClusterRole grows by `get`, `list` and `watch` on `nodes`, `list`, `watch` and `patch` on `sandboxsnapshots`, and `create` and `patch` on `events` of `events.k8s.io`. The node agent's is unchanged.

## What this amends

- ADR 0169 item 4 gains item 1 above for a SandboxSnapshot whose node is gone.
- ADR 0169 item 8's permissions of `mica-controller` gain item 3 above.

## Consequences

- A node registered again under the same name before the release keeps its SandboxSnapshots, as it is held again; its micad's leftover snapshot is reclaimed by its Reclaimer once no SandboxSnapshot of its uid is left (ADR 0176).
- `mica-controller` caches every SandboxSnapshot and every Node's metadata.

## Signs the decision was wrong

- Nodes are deleted and registered again under the same name often enough that a SandboxSnapshot is released while its snapshot is still on that node's micad.

## Options considered

- **Any node agent releases it** (garamsh/mica#1271). Rejected: a node agent would change another node's objects.
- **React to a Node's deletion alone.** Rejected: a SandboxSnapshot deleted after its Node was already gone brings no Node event.

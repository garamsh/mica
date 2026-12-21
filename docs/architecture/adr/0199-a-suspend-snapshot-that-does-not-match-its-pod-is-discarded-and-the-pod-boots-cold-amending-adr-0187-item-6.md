# ADR 0199: A suspend snapshot that does not match its Pod is discarded and the Pod boots cold, amending ADR 0187 item 6

> Status: accepted
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0187](0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md) item 6 refuses the create of a Pod whose Sandbox's suspend annotation names a snapshot the Pod cannot be restored from, as `FailedPrecondition`, until the annotation is taken off. The kubelet retries a refused create forever, and nothing on the node takes the annotation off: the Sandbox's owner does, and it does not know the create is refused. On garam-dev a bot's image was updated while the bot was suspended; the snapshot named the old image digest, the Pod's create failed with "the Sandbox's suspend snapshot ... does not match the Pod's images", and the Pod never started.

## Decision

1. **A suspend snapshot that does not match the Pod is discarded and the Pod boots cold.** At the container create of a Sandbox's Pod, an annotation naming another node, another handler or other images, one the node holds no record of, or one it cannot parse is not restored from: the VM boots as if the annotation were not there.
2. **The node agent records a Warning event on the Pod.** Its reason is `SuspendSnapshotDiscarded` and its message names the mismatch, such as the two image digests.
3. **The node agent deletes the snapshot it owns, and leaves the annotation.** The snapshot and record the node holds under the id the annotation names are deleted, and the pin ([ADR 0187](0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md) item 3) taken off the podTemplate as item 7 does. The annotation `sandbox.garam.sh/suspend-snapshot` is the Sandbox's owner's: the node agent neither removes nor rewrites it, and the owner clears it when it changes what the snapshot was taken of. A later Pod of the same Sandbox that finds the annotation still there boots cold again, with its own event. A snapshot or a pin that cannot be deleted refuses the create as `Unavailable`, and the kubelet tries again.
4. **A suspend that did not finish, and a snapshot older than its VM, are still refused.** Item 6 keeps refusing these as `FailedPrecondition`: they are settled by the node agent's own pass (item 8) in seconds, and a Pod booted before then would lose the memory its Sandbox kept.

## What this amends

- ADR 0187 item 6's refusal of an annotation naming another node, handler or image digest, one this node holds no record of, or one it cannot parse reads: the Pod boots cold with an event, item 1 to 3 above. Its other refusals stand.

## Consequences

- A Pod whose image changed while its Sandbox was suspended starts, without its memory, instead of failing for good.
- The memory a suspended Sandbox kept is lost when a Pod boots cold past it; the event says why.
- The Sandbox keeps naming a snapshot the node no longer holds until its owner clears the annotation.
- An annotation naming another node boots the Pod cold on this node and leaves the other node's snapshot, which that node's pass deletes once the annotation no longer names it.

## Signs the decision was wrong

- Owners lose memory they expected to keep: a mismatch that a retry would have settled, such as an image digest the node had not yet resolved, discards a snapshot.
- Owners ask for the Pod to wait instead of boot, so a mismatch they caused stays a refused create they can see.

## Errata

- 2026-12-22. The decision stands. §Decision item 4 says a suspend that did not finish is still refused, which holds only where nothing mismatches: a mismatch seen while a suspend of the same snapshot id is still unfinished, its record not yet annotated, deletes that snapshot too, because `toRestore` judges the mismatch before it asks whether the suspend finished (`host/internal/node/suspend.go` at 54b78cdbaa39fe6193cb5bf159547d3b0ff03835).

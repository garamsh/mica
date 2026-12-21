# ADR 0202: A suspend that keeps failing ends its Pod without its memory after three attempts or its grace period, and a suspend's take runs on a bound of its own, amending ADR 0187 items 2 and 4

> Status: accepted
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0187](0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md) item 4 refuses a Pod's Kill for as long as its suspend fails, so the VM's memory is never lost. Nothing bounds that: a suspend that fails on every attempt keeps the Pod Terminating for good and blocks a node drain.

On garam-dev node bot-2 (v0.1.0-dev.17) a Suspended Sandbox's Pod stayed Terminating. Its Kills ran on the kubelet's deadline, and the API server was slow. mvmd finishes a snapshot whose caller stopped waiting, because `daemon/internal/machine/service.go` runs each call on a context detached from the caller's. So a take the kubelet's deadline cut left a record with no digest. Cleaning that record up listed `suspend-<container>`, found nothing while mvmd was still writing it, and forgot it. mvmd then finished the snapshot under the cut attempt's request ID. The next Kill's snapshot was answered "exists under another request ID or another Machine", so the attempts that followed failed, or took the snapshot again and deleted it, Kill after Kill.

## Decision

1. **A suspend's take runs on a bound of its own.** Once the node agent has read the Sandbox and the Pod, it records the snapshot, takes it, records its digest, writes the annotation and the pin, and records that, on a context detached from the Kill's, bounded at 5 minutes. A take the kubelet stops waiting for runs to its end, and the Kill then stops the VM. What a failed suspend puts right, and the event it records, run on their own 30-second bound.
2. **A snapshot mvmd answers as taken is replaced.** When mvmd answers the suspend's snapshot as taken, the node agent deletes the snapshot mvmd holds under that id, by its digest, and writes the VM again once. A snapshot left under the id is older than the VM.
3. **A record with no digest is deleted by its id.** When mvmd does not list a recorded snapshot that has no digest, the node agent still asks mvmd to delete it by its id. mvmd refuses that while a snapshot call of the id runs, so the record stays until mvmd has finished the snapshot, and the next pass deletes it.
4. **A suspend that keeps failing ends the Pod without its memory.** Each failed suspend of a VM is counted in the node agent's records, with the time of the first failure. A failure answers the Kill `Unavailable` with a Warning event `SuspendSnapshotFailed`, as before, while fewer than 3 attempts have failed and the Pod's `terminationGracePeriodSeconds` has not passed since the first failure. A Pod that cannot be read gets the Kubernetes default of 30 seconds. Past either bound the node agent records a Warning event `SuspendMemoryNotKept` on the Sandbox, naming the attempts, the time they took and the last error, and the Kill goes ahead. Every later Kill of that VM goes ahead too, and the next Pod boots cold, since no finished suspend names a snapshot. A read of the Sandbox that fails, such as an API server timeout, counts as a failed attempt. A suspend that succeeds clears the count.

## What this amends

- ADR 0187 item 2's order is kept. The snapshot, the record of its digest, the annotation and the pin no longer run on the Kill's deadline but on a 5-minute bound of their own (item 1 above). A snapshot mvmd answers as taken is replaced (item 2 above).
- ADR 0187 item 4's "the kubelet's next Kill tries again" holds while fewer than 3 attempts have failed and the Pod's termination grace period has not passed since the first failure. Past either bound the Pod ends without its memory (item 4 above).

## Consequences

- A Pod whose suspend cannot succeed ends within its grace period or three Kills, and a node drain finishes.
- A Sandbox loses the memory it asked to keep when the node cannot write it in time. The Warning event says so and why.
- A Kill can hold the suspend lock for up to 5 minutes while a take runs. The kubelet's next Kill of the same VM waits for it, then finds the VM kept.
- The node agent's records keep one entry per Sandbox whose suspend failed, until the suspend succeeds or the VM is no longer held.

## Signs the decision was wrong

- Sandboxes lose memory to failures a retry after the grace period would have settled: `SuspendMemoryNotKept` events whose errors are transient, such as API server timeouts that cleared seconds later.
- Owners ask for a longer bound than the Pod's grace period, or for the Pod to stay Terminating, because cold boots cost them more than a blocked drain.
- A take still outlives its 5-minute bound on a loaded node, so `suspend-<container>` snapshots are again left with no record naming their digest.

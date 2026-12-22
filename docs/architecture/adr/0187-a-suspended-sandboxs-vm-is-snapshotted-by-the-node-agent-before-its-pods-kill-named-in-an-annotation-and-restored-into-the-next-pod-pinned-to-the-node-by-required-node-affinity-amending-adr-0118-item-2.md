# ADR 0187: A Suspended Sandbox's VM is snapshotted by the node agent before its Pod's Kill, named in an annotation and restored into the next Pod, pinned to the node by required node affinity, amending ADR 0118 item 2

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2 has `operatingMode: Suspended` keep memory: "the shim first writes the VM's snapshot to the store and records its reference in an annotation, and the next Pod restores it", and while the store is the node's directory (item 8) the next Pod is pinned to that node by node affinity. Item 17 puts `Suspended` last in the fast-resume order, with mica-bench numbers. garamsh/mica#1090 builds it.

Since [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) the shim runs no VM: it forwards each Task API call, Kill among them, to the node agent, which holds the VM and its records. agent-sandbox's controller deletes the Pod of a Sandbox made Suspended and builds a Pod from `spec.podTemplate` only when it creates one; its later writes to a Pod are metadata patches. The node agent already snapshots a VM on the node's micad and restores a container from a held snapshot ([ADR 0167](./0167-a-vm-asleep-on-the-nodes-disk-is-a-snapshot-whose-machine-is-ended-its-pod-memory-request-shrinks-in-place-and-a-wake-restores-at-once-on-the-nodes-wake-reserve-while-the-grow-is-asked.md), [ADR 0169](./0169-a-sandboxsnapshot-is-taken-and-deleted-by-the-node-agent-that-runs-its-sandbox-held-by-a-finalizer-and-a-sandbox-annotated-with-one-of-its-own-namespace-is-restored-on-that-node.md)).

## Decision

1. **The node agent takes the snapshot, at the Pod's Kill.** When the kubelet stops a Pod's container (a Kill of its task, not of an exec, with any signal, since every signal to the container's own process stops its VM), the node agent reads the Pod's Sandbox; when it is `operatingMode: Suspended` and not being deleted, it writes the running, paused or on-disk VM to a snapshot on the node's micad, named `suspend-<container>`, before it stops the VM. One Kill's snapshot and signal run before the next Kill's suspend or a pass (item 8) starts. The shim binary is unchanged; "the shim" of ADR 0118 item 2 is the shim API's side in the node agent.
2. **Order: record, snapshot, annotation, then the Pod ends.** The node agent records the snapshot in its records before it takes it, so a restart cannot leave a snapshot it does not know, and they hold it against reclaim; then it takes the snapshot and records its digest; then the Sandbox's annotation `mica.garam.sh/suspend-snapshot` is set to JSON `{"node","handler","snapshotId","digest","imageDigest"}`; then the pin (item 3) is written; only then does the Kill stop the VM. A later Kill of the same container whose snapshot is annotated and whose VM an earlier Kill signalled, such as the kubelet's SIGKILL, stops it at once. A snapshot of the same id that no finished suspend names is older than the VM: it is deleted and the VM written again, never taken as the Kill's own because micad answers the id as taken.
3. **The pin is required node affinity on the podTemplate.** The node agent records the podTemplate's required node affinity terms, then ANDs a `matchFields` requirement `metadata.name In [<node>]` into every term of `spec.podTemplate.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution`, replacing a term's own `metadata.name` field and adding one term when there is none, against the Sandbox's resourceVersion it read. The controller builds the next Pod from it; the running Pod is not recreated. No placement controller and no `Machine` resource is made (ADR 0118 item 1).
4. **A failed snapshot does not end the Pod.** A snapshot, record, annotation or pin that fails answers the Kill `Unavailable`, leaving the VM running, and records a Warning event `SuspendSnapshotFailed` on the Sandbox naming the error; the kubelet's next Kill tries again. Since the VM runs on, a snapshot already taken is taken off the Sandbox (item 7) and deleted; what cannot be taken off then, a pass takes off. A Sandbox the node agent cannot read refuses the Kill the same way.
5. **A Pod with a device keeps no memory.** A Pod that asks for a device, which has no snapshot (ADR 0118 item 14), ends without one and records a Warning event `SuspendMemoryNotKept`.
6. **The next Pod restores when the annotation exists, otherwise boots fresh.** At the container create of a Sandbox's Pod the node agent restores the VM from the annotated snapshot. An annotation naming another node, another handler or another image digest, one this node holds no record of, one whose suspend did not finish, one taken of a VM that still runs and no Kill signalled, or one it cannot parse is refused as `FailedPrecondition`, so the Pod does not boot without the memory its Sandbox kept nor with memory its VM outdated; taking the annotation off boots it anew.
7. **After the restore the annotation and the pin come off.** The node agent removes the annotation and puts back the terms it recorded (item 3) while the podTemplate still holds just the pin over them; terms changed since lose only its own `metadata.name` requirement, a term it emptied dropped. It records an event `SuspendSnapshotRestored` and hands the snapshot to the restored container, which deletes it with its other stale snapshots.
8. **A snapshot no Pod is to restore is deleted.** The node agent looks at its suspend snapshots every 2 seconds. It deletes one whose Sandbox is gone or is another of the same name (another uid). It takes off the Sandbox (item 7) and deletes one whose suspend did not finish, one the annotation no longer names, and one taken of a VM that still runs, no Kill having signalled it, while the Sandbox is no longer `Suspended`; a Kill of that VM while the Sandbox is not `Suspended` does the same before the VM ends, refusing the Kill `Unavailable` when it cannot.

## What this amends

- ADR 0118 item 2's "the shim first writes the VM's snapshot to the store" reads: the node agent writes it, at the Kill the shim forwards, to the node's micad; the store of item 8 holds it once there is one.

## Consequences

- Suspending takes as long as the snapshot; a Sandbox whose snapshot keeps failing keeps its Pod and its node's resources until the cause is fixed or the Sandbox is deleted, and its events say why.
- The next Pod waits for its node: a node that is full or gone leaves it Pending until the annotation is taken off.
- The node agent's ServiceAccount patches a Sandbox's spec as well as its metadata, which its `patch` on `sandboxes` already allows, and creates events in a Sandbox's namespace.

## Signs the decision was wrong

- Suspended Pods stay up for long because snapshots fail, and operators ask for the Pod to end without memory instead.
- Sandboxes stay Pending on a pinned node often enough that the store of ADR 0118 item 8 is needed before the next version.
- agent-sandbox starts reconciling a running Pod against `podTemplate`, so the pin recreates Pods.

## Options considered

- **Snapshot in the shim binary.** It holds no VM since ADR 0126; it would call the node agent for the snapshot anyway.
- **Pin by a mutating webhook on the Pod in mica-controller.** It would act on the Pod rather than the Sandbox, with a webhook in the scheduling path for every Pod of the class, and the pin would not be visible on the Sandbox.
- **End the Pod without memory when the snapshot fails.** The workspace would lose its memory silently; the issue asks that it does not end.
- **Pin by a label and `nodeSelector`.** A node label is the node's, not the Sandbox's, and `nodeSelector` cannot be removed from a template without overwriting a user's own selector.

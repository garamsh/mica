# ADR 0172: A template snapshot is made once per node by the node agent booting the template in a Machine of its own, a restore from it gives the guest a new hostname and machine ID, and a warm pool's VM waits on the node's disk

> Status: proposed
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2 makes a create a restore: a `SandboxTemplate` annotation, `mica.garam.sh/template-snapshot`, has the node agent boot the template once per node, snapshot it when ready and restore each new Sandbox from it with a new identity; a `SandboxWarmPool`'s members are Pods whose VM is not started, restored when claimed; a restore gives a new VM generation ID, reseeds the guest and steps its clock. [ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 7 puts the baked plugins in the template's key. garamsh/mica#1091 asks for it. What is already there: both VMMs give a restored VM a new generation ID by themselves, and `CatchUp` reseeds and sets the clock ([ADR 0016](./0016-a-restored-guest-reseeds-from-host-entropy-and-takes-its-time-from-the-host.md)) and applies the new Machine's addresses; snapshots are OCI artifacts on the node ([ADR 0150](./0150-a-machine-snapshot-is-stored-as-an-oci-artifact-of-4-mib-chunks-in-the-nodes-image-layout-unpacked-once-for-a-restore-and-named-to-clients-by-its-manifest-digest.md)); a VM asleep on the node's disk is a snapshot whose Machine is ended, restored at its wake ([ADR 0167](./0167-a-vm-asleep-on-the-nodes-disk-is-a-snapshot-whose-machine-is-ended-its-pod-memory-request-shrinks-in-place-and-a-wake-restores-at-once-on-the-nodes-wake-reserve-while-the-grow-is-asked.md)). What ADR 0118 leaves open is what the new identity is and who asks for it, whose VM is snapshotted, what the key holds, how a pool member waits and how a claim is seen, and when a snapshot goes.

agent-sandbox v1.0.1 (the controller's pin) writes the template's name on a Sandbox it makes from a claim or a pool as the annotation `agents.x-k8s.io/sandbox-template-ref`, marks a pool's Sandbox with the label `agents.x-k8s.io/warm-pool-sandbox`, and takes that label off when a claim adopts it (`extensions/controllers/sandboxclaim_controller.go`, `completeAdoption`).

## Decision

1. **The annotation.** `mica.garam.sh/template-snapshot: "true"` on a `SandboxTemplate` turns it on; any other value or none boots every Sandbox. The constant is `workspaceapi.AnnotationTemplateSnapshot`.
2. **A new identity is asked for by the restore.** Restore Machine takes `hostname` (release 6 of `v1alpha2`), a DNS label. With it the daemon draws 16 random bytes for a machine ID and sends `CatchUp` a `GuestIdentity` of the hostname and that ID; the Guest Agent, after the clock and before the network, sets the kernel's hostname and writes `/etc/hostname` and `/etc/machine-id` (mode 0444, replaced by rename) where the workload's `/etc` exists. Without it the snapshot's identity stays, so a wake from the node's disk keeps its own. The addresses are the new Machine's, as at every restore, and the generation ID and reseed are the VMM's and ADR 0016's.
3. **The node agent snapshots the template, not a workspace.** At a container create, `mica-node` reads the Pod's Sandbox; when it names a template whose annotation is on and the handler's micad serves release 6, it computes the key: the hex SHA-256 of the template's namespace and name, the handler, each driver's name, version and CPU model from runtime info, the image digest, the command, environment, user and working directory, the probes, and the template's `mica.garam.sh/plugins` annotation. A key the node holds a snapshot for restores the container's VM from it at the start with the Pod's name (its first DNS label) as hostname. A key it lacks boots this container and queues the key: a pass of `mica-node` boots a Machine `template-<16 hex of the key>` with the same parameters outside any Pod's cgroup, waits up to 5 minutes for it to run with every probe passing, snapshots it under the same identifier, ends it, and records the snapshot. A Sandbox annotated `mica.garam.sh/from-snapshot` is restored from that snapshot instead (ADR 0169).
4. **A warm pool's VM waits on the node's disk.** A container whose Sandbox carries the warm-pool label at its create, of a key the node holds, is recorded at its start as a VM asleep on the node's disk whose snapshot is the template's, with the cause `WarmPool` and no Machine. Every second `mica-node` reads each such Sandbox; once the label is gone (a claim adopted it) or the Sandbox is gone, it wakes the VM, which restores it with the new identity. Any use first (an exec through CRI, a node-API call, the wake proxy) wakes it the same way. Its Pod's memory request shrinks and grows as any VM at that depth does (ADR 0167).
5. **A template snapshot is the node's.** A wake or a container's deletion never deletes it. A newer key made for the same template supersedes the older snapshots, and a superseded one is deleted once no container waits to be restored from it.
6. **Permissions.** The node agent's ServiceAccount needs `get` on `sandboxtemplates` of `extensions.agents.x-k8s.io`; the chart grants it (#1112).

## Consequences

- A Sandbox of an annotated template starts by a restore on every node but the first create there, and a claim from a warm pool restores within a second of the adoption plus the restore, or at once when the client calls the node API first.
- The template's Machine runs briefly outside any Pod, so its memory is not counted by the scheduler while it boots.
- A restored workspace's command, environment and probes are the template's; the key holds them, so a Sandbox that changes any of them gets a snapshot of its own.
- A program that kept the template's hostname or machine ID in memory before the snapshot keeps it; only the kernel's and the files are replaced.
- A node whose micad serves a release before 6 boots every Sandbox, and `mica-node` logs why.

## Signs the decision was wrong

- A once-a-second read of each pool Sandbox loads the API server, or misses the 1 s target, so a watch is needed.
- Workloads read their hostname before `CatchUp` finishes and cache the template's.
- Keys that differ only by environment multiply snapshots on the node's disk beyond the budget #1127 sets.

## Options considered

- **Snapshot the first workspace once it is ready.** Rejected: it would carry that workspace's state and identity into every other.
- **The guest makes up its own identity at every restore.** Rejected: a wake from the node's disk is also a restore and must keep its identity; only the client knows which restore is a new workspace.
- **A pool member as a Machine created and not started.** Rejected: a start boots; the node-disk depth already restores at a wake, and the pool member is one with no Machine.
- **Watch Sandboxes for the claim.** Deferred: the poll is simpler and the node-API wake already gives a caller its VM at once.

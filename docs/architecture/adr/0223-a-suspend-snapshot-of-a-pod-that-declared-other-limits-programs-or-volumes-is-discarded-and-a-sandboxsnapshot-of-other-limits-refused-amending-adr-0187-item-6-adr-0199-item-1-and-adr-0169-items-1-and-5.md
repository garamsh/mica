# ADR 0223: A suspend snapshot of a Pod that declared other limits, programs or volumes is discarded, and a SandboxSnapshot of other limits is refused, amending ADR 0187 item 6, ADR 0199 item 1 and ADR 0169 items 1 and 5

> Status: accepted
> Date: 2026-12-23

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A restored VM keeps the vCPUs, the memory and the programs it was saved with. Nothing recorded what a VM was made from, and a suspend snapshot was compared with the next Pod by node, handler, image digests and claims alone ([ADR 0187](0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md) item 6, [ADR 0199](0199-a-suspend-snapshot-that-does-not-match-its-pod-is-discarded-and-the-pod-boots-cold-amending-adr-0187-item-6.md), ADR 0221). A Sandbox suspended, given other CPU, memory or environment and started again therefore ran its old VM, and nothing said so (issue #1398). A SandboxSnapshot restored into a Pod of other limits did the same.

The opposite error is the larger one: a difference found where the template is unchanged costs a bot its memory at every suspend. Two Pods of one template, as the API server returns them, differ in name, uid, node, addresses, the pin's affinity, the service account token volume's name, and a memory request that disk sleep lowers.

## Decision

1. **The node agent records what the Pod declares when it makes the VM, and the suspend record keeps it.** It holds, per container, init containers included: the CPU and memory limits; and one digest of `command`, `args`, `workingDir`, `env` and `envFrom` as declared, the security context (its user and group), the volume mounts and `restartPolicy`. For the Pod it holds the CPU and memory limits of `spec.resources`, and one digest of the security context, `shareProcessNamespace` and the volumes.
2. **A declaration that differs is a mismatch of ADR 0199.** The snapshot is deleted, the Pod boots cold, and the Warning event `SuspendSnapshotDiscarded` names what differs: a limit with both sizes (`container workspace: memory 2Gi, now 3Gi`), other containers with both lists, and any other difference by the container or the Pod alone. No value of an environment variable is in an event, a log, an error or a record.
3. **What one unchanged template gives two Pods is not compared.** The declarations of the two Pods are compared, not their OCI configurations: the name, uid, addresses, node, affinity, the resolved values of field references and every resource request are not among them, and the service account token volume `kube-api-access-*` and its mounts are left out. Two quantities of one size are equal however they are written.
4. **A record without a declaration is restored as before.** A record written by an earlier release, and a VM made by one, hold none. A Pod whose suspend snapshot is discarded boots, from its template snapshot where it has one, and is not restored from the SandboxSnapshot its Sandbox was created from, which is older than what was discarded.
5. **A SandboxSnapshot states its limits, and a Pod of others is refused.** `status.limits` holds the CPU and memory limits of the Pod's containers and of the Pod. The create of a container that would be restored from it into other limits is refused as `FailedPrecondition`, naming both sizes, as another image is. A VM restored from a record or SandboxSnapshot that states no limits has limits the node does not know, so a SandboxSnapshot of it states none, and nor does one of a VM restored from it. A SandboxSnapshot without `status.limits` is restored as before. Its programs, environment and volumes are not compared.

6. **A Sandbox whose suspend gave up is not restored from its SandboxSnapshot.** The give-up of ADR 0202 says the next Pod boots cold. The node records it by the Sandbox's uid, and until a later suspend of the Sandbox keeps a VM's memory, a Pod of it whose Sandbox names no suspend snapshot boots, from its template snapshot where it has one.
7. **A template snapshot no key names any more is reclaimed.** A record states what its key took from the node agent and the handler: a form number raised when the key takes another input, the drivers and the default kernel. One that states otherwise than the handler now gives, or states nothing, is stale as ADR 0176 item 2 has it, and goes under the same grace once no container waits to be restored from it. A handler that does not answer keeps its templates.

## What this amends

- ADR 0187 item 6 and ADR 0199 item 1: an annotation naming a snapshot of a Pod that declared otherwise is a mismatch like another image, and the Pod boots cold.
- ADR 0199 item 1: a Pod whose suspend snapshot is discarded, for any reason, does not boot as if the annotation were not there where its Sandbox names a SandboxSnapshot: that one is not restored.
- ADR 0169 item 1: the status also holds the limits. Item 5: `mica-node` checks them before it restores, and restores none into a Pod of item 6.
- ADR 0176 item 2: a template record also owns nothing once no key names its snapshot (item 7).

## Consequences

- A Sandbox suspended and started with other limits, environment, programs, security context or volumes boots with them, without its memory. The annotation stays the owner's, as ADR 0199 has it.
- A VM made before the upgrade to this release is suspended without a declaration, so a change made to its Sandbox while it is suspended is restored as before. The VM restored then records the new Pod's declaration, which it was not made with, so only a later change is seen.
- A changed Secret or ConfigMap behind `env[].valueFrom` or `envFrom` is not seen: the programs keep the old value.
- A change to a label or annotation that an environment variable or a volume reads through a field reference is not seen: the declaration is unchanged.
- The `ephemeral-storage` limit, the ports, the probes, the lifecycle hooks and the fields of a container and of the Pod that item 1 does not name are not compared.
- After an upgrade to this release every template snapshot of before is reclaimed, and the first Pod of each template on each node boots while it is made again.
- A suspend cut off before it named its snapshot, which a pass then discards, sets no mark: a Pod that follows without another suspend is restored from the SandboxSnapshot.
- An admission webhook that gives each Pod another environment variable, volume or mount makes every suspend of its Sandboxes boot cold, and the event names the container or the Pod.

## Signs the decision was wrong

- `SuspendSnapshotDiscarded` events naming a container's environment or the Pod's volumes on Sandboxes whose template did not change.
- An upgrade of the node agent's Kubernetes libraries changes a digest of an unchanged declaration.
- Owners lose memory to a change the VM could have taken, such as a CPU limit that rounds to the same vCPUs.

## Options considered

- **Compare the OCI configurations.** Rejected: they carry the Pod's name, addresses, resolved field references and the kubelet's per-Pod mounts.
- **Compare the VM's size alone.** Rejected: a changed environment would still run the old programs, and a limit the VM rounds away still governs the Pod's cgroup.
- **Read the Pod's declaration at the suspend.** Rejected: the Pod can be changed in place while it runs, and the VM keeps what it was made with.

# ADR 0169: A SandboxSnapshot is taken and deleted by the node agent that runs its Sandbox, held by a finalizer, and a Sandbox annotated with one of its own namespace is restored on that node

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 8 makes `SandboxSnapshot` the one name a caller has for a snapshot: snapshot, list, delete and create-from. Snapshots are stored on the node, in the OCI layout of [ADR 0150](./0150-a-machine-snapshot-is-stored-as-an-oci-artifact-of-4-mib-chunks-in-the-nodes-image-layout-unpacked-once-for-a-restore-and-named-to-clients-by-its-manifest-digest.md), until an S3 store comes; item 14 gives a workspace with a VFIO device no snapshot. garamsh/mvmd#1143 asks for the resource, its taking, its deletion with the blobs, and a new Sandbox from one, pinned to its node while it is stored there. What ADR 0118 leaves open is who acts on the resource, how its deletion waits for the blobs, how a Sandbox names one, how a Pod reaches the node, what counts as a device, and what a failure does.

## Decision

1. **The resource.** `SandboxSnapshot` (`mvmd.garam.sh/v1alpha1`, namespaced) has `spec.sandboxName`, a Sandbox of its own namespace, fixed at create by the CRD. Its status is the node, the runtime handler, mvmd's snapshot identifier and manifest digest, the image's digest, the size mvmd lists and when it was stored, and the condition `Ready`. The type and CRD are in `lib/workspaceapi/`.
2. **The node agent takes it.** `mvm-node` lists the cluster's SandboxSnapshots every 2 seconds. One with no `Ready` condition whose Sandbox's Pod it runs, found as the Pod of the same namespace and name (ADR 0155), it takes: it adds the finalizer `mvmd.garam.sh/snapshot`, writes its node, handler and the identifier `sandbox-snapshot-<uid>` in the status, then asks Snapshot Machine, and writes the digest, size and `Ready` `True` (`Taken`). Each write is made against the resource version it read. A VM asleep on the node's disk is woken first; one paused in memory stays paused; the VM is held from sleeping meanwhile. A repeat after a restart finds the snapshot by its identifier.
3. **A failure stays.** A snapshot mvmd refuses or fails is `Ready` `False` with reason `SnapshotFailed` and mvmd's message, and is not tried again; a Pod that asks for a device is `DeviceAttached`, naming the devices, and one whose VM is not running `VMNotRunning`. The caller deletes it and creates another. An API server or mvmd that cannot be reached is tried again on the next pass.
4. **Deletion.** The node named in the status deletes the snapshot on its mvmd with Delete Snapshot, which removes the blobs no other snapshot holds (ADR 0150 item 3), and only then takes the finalizer off. It deletes only `sandbox-snapshot-<uid>` of the SandboxSnapshot's own uid: a status naming another identifier, which may be another namespace's snapshot, has its own deleted by identifier alone. One no node took holds nothing, and any node lets it go.
5. **Create from it.** A Sandbox's annotation `mvmd.garam.sh/from-snapshot` names a SandboxSnapshot of its own namespace, by name alone. `mvm-controller`'s Sandbox webhook refuses at create a value with a namespace, or one that names no `Ready` SandboxSnapshot there, and refuses any change of the annotation after create; its SandboxSnapshot webhook refuses a create whose Sandbox is not in its namespace. When `mvm-node` creates the Pod's container, it restores the snapshot at the container's start in place of booting the image, after checking again that it is ready, names the identifier of its own uid, is on this node, of the Pod's handler and of the image the Pod pins.
6. **Pinned to the node.** A mutating webhook of `mvm-controller` adds, to a new Pod of an mvmd RuntimeClass whose controlling owner is a Sandbox with the annotation, a required node affinity on the node's name (`matchFields` `metadata.name`) added to each term the Pod has, and refuses the Pod while the SandboxSnapshot cannot be restored. The pin follows the status, so it ends when the snapshots move to the S3 store.
7. **A device.** A Pod asks for a device when a container requests or limits an extended resource (anything but CPU, memory, storage and huge pages) or the Pod has a resource claim; ADR 0118 item 3 makes such fields the way a workspace asks for a device.
8. **Permissions.** The node agent's ServiceAccount needs `get`, `list` and `patch` on `sandboxsnapshots` and `patch` on `sandboxsnapshots/status`; `mvm-controller`'s needs `get` on `sandboxsnapshots` and `sandboxes`. The chart grants them (#1112).

## Consequences

- A caller needs nothing but the API server: `kubectl get sandboxsnapshots` lists them with the node and readiness, a delete deletes the blobs, and a Sandbox from one names it in an annotation.
- A Sandbox from a snapshot runs only where it is stored, so it waits while that node is full or down; this is the price of node-local storage until the S3 store.
- A restored VMM runs in its Pod's cgroup, as a VM woken from the node's disk does, when the handler's mvmd serves release 5 of the runtime API (ADR 0168); an older one restores it in mvmd's own parents, and `mvm-node` logs it.
- The restored VM is the snapshot's: the Pod's command, environment and memory request are not applied to it, and only its image must match.
- A Sandbox whose VM is snapshotted is not paused or moved to the disk while it is taken.

## Signs the decision was wrong

- Callers recreate SandboxSnapshots after transient failures often enough that a retry would have been cheaper than the deletion.
- A list of every SandboxSnapshot from every node every 2 seconds loads the API server on a large cluster, and a watch is needed.
- Pods restored from a snapshot wait long for a full node, so callers want a snapshot copied to another node before the S3 store.

## Options considered

- **The controller takes snapshots through the node API.** Rejected: the node agent already holds the VM and its sleep state, and a second path to Snapshot Machine would need the controller to reach every node.
- **A namespace in the annotation, checked against RBAC.** Rejected: a snapshot holds the guest's memory and disk, all the workspace wrote, so a Sandbox of another namespace restoring it would read another team's workspace; the issue refuses it outright.
- **Pin by a node selector the caller writes.** Rejected: the caller would have to read the status and keep it in step, and a Sandbox from a template could not.
- **Retry a failed snapshot.** Rejected for now: a snapshot taken later is of a different moment of the VM, which the caller did not ask for.

## Amendment (garamsh/mvmd#1279)

Item 4 leaves a SandboxSnapshot taken on a node the cluster no longer holds to that node, which will never let it go. `mvm-controller`, watching Nodes and SandboxSnapshots, takes the finalizer off such a SandboxSnapshot once it is being deleted and records the event `NodeGone` on it, the snapshot having gone with the node; a node agent changes no other node's SandboxSnapshot. To item 8 this adds `list`, `watch` and `patch` on `sandboxsnapshots`, `get`, `list` and `watch` on `nodes`, and `create` and `patch` on `events.k8s.io` events for `mvm-controller`.

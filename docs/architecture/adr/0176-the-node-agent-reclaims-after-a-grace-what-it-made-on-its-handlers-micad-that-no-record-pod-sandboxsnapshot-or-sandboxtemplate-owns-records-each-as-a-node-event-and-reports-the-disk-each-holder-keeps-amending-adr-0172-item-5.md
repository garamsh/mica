# ADR 0176: The node agent reclaims, after a grace, what it made on its handlers' micad that no record, Pod, SandboxSnapshot or SandboxTemplate owns, records each as a Node event, and reports the disk each holder keeps, amending ADR 0172 item 5

> Status: proposed
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0034](./0034-the-node-reclaims-nothing-by-its-own-policy-and-the-runtime-api-lists-and-removes-what-it-holds.md) leaves reclaiming to micad's client, and on a cluster node that client is the node agent ([ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md)). Its own flows delete what they make: a container's Delete its Machine and node-disk snapshots, a SandboxSnapshot's deletion its snapshot, a newer template key the template's older snapshot. What those flows miss grows: a Pod whose Delete never came (a containerd that lost the shim, a node agent stopped mid-call), a Machine or snapshot made just before a crash and never recorded, a SandboxSnapshot whose finalizer was taken off by hand, and a template snapshot whose SandboxTemplate was deleted or changed while no new Sandbox came to supersede it. [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 8 names what follows: a node whose disk is full leaves a `Suspended` workspace's wake `Pending` (garamsh/mica#1110).

Candidates weighed:

- **A pass of the node agent that lists each handler's micad and deletes what it named and nothing owns, after a grace** — chosen. The owners are already readable: its records, the Pod by namespace, name and uid, the SandboxSnapshot by the uid its snapshot's identifier carries, the SandboxTemplate by name and generation.
- **micad reclaims by age or space.** ADR 0034 rules it out: micad cannot tell what its client still means to restore.
- **Delete at once when no owner is found.** A Machine is created and a snapshot taken a moment before the record or status that owns it is written, and an API server read can lag; a deletion then would break what was being made.

## Decision

1. **What the node agent names.** A Machine carrying the annotation `mica.garam.sh/sandbox-id` (every Machine it creates, a template's empty, and a restored one by its snapshot's), and a snapshot named `sandbox-snapshot-<uid>`, `template-<16 hex>`, or `<container>-s<n>` taken from the Machine `<container>` or `<container>-r<n>`. Nothing else on a handler's micad is touched.
2. **What owns it.** A Machine or snapshot its records name (a container's Machine, a restore asked for, a node-disk, stale, from-snapshot or template snapshot, a template record), a template Machine or snapshot being made, and a `sandbox-snapshot-<uid>` whose SandboxSnapshot the API server lists, being deleted or not. A Pod record whose Pod the API server does not have, or has under another uid, owns nothing, nor do the VM and snapshots of its container. A template record owns nothing once its SandboxTemplate is gone, no longer annotated `mica.garam.sh/template-snapshot: "true"`, or of another `metadata.generation` than the one the snapshot was made at, as long as no container waits to be restored from it.
3. **The grace.** A pass, once a minute, lists each handler's micad first and the owners after, so an owner made after the listing is seen. What is found unowned on every pass for `--reclaim-after` (default 30 minutes; zero or less is refused) is checked again under the records' lock and deleted: a Machine stopped at once and deleted with its root disk, a snapshot deleted with its blobs, a Pod's VM ended and its snapshots, records and waiters dropped as a Delete would. Whatever cannot be read (a list that fails, a Pod, SandboxSnapshot or SandboxTemplate read that is not a not-found) counts as owned for that pass, and anything found owned again restarts its grace. The clock is in memory, so a restart restarts it.
4. **The record.** Each reclaim is logged and recorded as an Event of type `Normal`, reason `Reclaimed`, on the Node (`--node-name`), naming what went, its handler, its bytes and how long it was unowned. The node agent's ServiceAccount needs `create` on `events`.
5. **The disk.** `mica.node.disk.usage` reports the bytes each handler's micad lists for the Machines' root disks and the snapshots at the last pass, by holder (`Machine`, `NodeSnapshot`, `SandboxSnapshot`, `Template`, `Unowned`, `Other`), and `mica.node.reclaimed` counts reclaims by holder.
6. **Without an API server** the node agent reclaims nothing, since no owner can be read.

This amends ADR 0172 item 5: a template snapshot is also deleted when its SandboxTemplate is gone or changed, not only when a newer key supersedes it. ADR 0034 stands for micad: the node agent is the client whose policy it is.

## Consequences

- What the node agent made and lost comes off the node's disk within the grace and a pass, and the Node's events say what went.
- A Pod deleted while its node agent was down loses its VM once the grace has passed after the node agent's start; a kubelet that comes back to delete it later finds no container.
- A node-local disk (Create Disk) is not reclaimed: the node agent makes none, so it cannot tell whose one is.
- The usage counts each snapshot's listed size, so blobs two snapshots share are counted twice, and a root disk is its listed size, not the blocks a sparse file holds.
- A template whose spec changes in a way that does not change its key loses its snapshot once, and the next Sandbox of it boots and queues another.

## Signs the decision was wrong

- A Machine or snapshot deleted that something still needed: a VM that a Pod still running lost, or a restore that found its snapshot gone, which would mean an owner this pass does not read.
- A node's disk that still fills with what the node agent made, which would mean an owner read that keeps what nothing uses.
- An operator who sets the grace so long that the disk fills first, which would call for reclaiming by space under pressure as well as by age.

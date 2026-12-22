# ADR 0168: Restore Machine takes a cgroup as Create Machine does, and the node agent restores a container's VM from the disk into the container's cgroup, amending ADR 0160 item 2 and ADR 0167 item 2

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0160](./0160-a-machine-may-name-a-cgroup-its-vmm-and-supervisor-run-below-and-records-its-entrypoints-end-and-the-node-agent-answers-a-containers-exit-and-output-from-them-amending-adr-0155-item-4.md) item 2 gives Create Machine a `cgroup` and states that a restored Machine has none, since a restore then took only what it took before. [ADR 0167](./0167-a-vm-asleep-on-the-nodes-disk-is-a-snapshot-whose-machine-is-ended-its-pod-memory-request-shrinks-in-place-and-a-wake-restores-at-once-on-the-nodes-wake-reserve-while-the-grow-is-asked.md) item 2 then made a wake from the node's disk a restore into a new Machine, so a woken VM's VMM and supervisor run in micad's own parents, outside the Pod's cgroup: the kubelet does not account their memory and the Pod's limit does not bound them (garamsh/mica#1195). A field added keeps the version and is a new release ([ADR 0156](./0156-the-runtime-api-numbers-its-requirements-has-releases-within-a-version-reported-by-runtime-info-and-retires-a-deprecated-element-only-in-a-new-version.md)).

Alternatives:

- **Record the origin's cgroup in the snapshot and restore into it** — rejected. A snapshot may be restored as another Machine, beside its origin or for another client, and a cgroup is the client's placement of one Machine, not part of the VM; it would also make a snapshot taken before the field differ from one taken after.
- **Move the VMM into the Pod's cgroup from the node agent after the restore** — rejected. The runtime API names nothing of its host, and the node agent would write cgroups micad made and removes.

## Decision

1. **Restore Machine takes an optional `cgroup`** under the rules of Create Machine's (ADR 0160 items 1 and 2): the same two forms, the same refusal of other text, the cgroup made at each start below a parent that must exist, with `supervisor` and `vmm` below it, recorded in the Machine's state directory and removed once the VMM has ended. Inspect and List report it as given. It is part of what a repeat of the request is compared on, so another cgroup under the same request ID is a conflict. A snapshot carries none: a restore that names none keeps the node's parents, whatever its origin had. It is release 5 of `v1alpha2` (RA-170). This replaces ADR 0160 item 2's "A restored Machine has none".
2. **A restore whose cgroup's parent is gone fails** as a restore whose VMM does not start does (RA-33): no Machine exists, and the failure is remembered under its request ID.
3. **The node agent restores a container's VM from the disk into the container's cgroup** (amending ADR 0167 item 2): the wake's Restore Machine names the `linux.cgroupsPath` the container was created with, to a micad that reports release 5 or later. An older one gets none and the node agent logs it, as ADR 0160 item 4 does for a create.

## Consequences

- A VM woken from the disk is accounted to its Pod as one created by the container is, and the wake reserve (ADR 0167 item 4) covers the grow's wait only, not memory outside the Pod's cgroup.
- `RestoreSnapshotRef` of the daemon's Machine service takes the cgroup beside the snapshot reference.
- The conformance scenario `RestoreCgroup` names cgroups directly below the cgroup v2 root, the one parent every node has, since a restore starts its VMM.

## Signs the decision was wrong

- A wake fails because the container's cgroup is gone while its Pod still runs, as when the kubelet removes a container's scope while its VM sleeps on the disk.
- A client restores one snapshot into several cgroups and expects the snapshot to say which.

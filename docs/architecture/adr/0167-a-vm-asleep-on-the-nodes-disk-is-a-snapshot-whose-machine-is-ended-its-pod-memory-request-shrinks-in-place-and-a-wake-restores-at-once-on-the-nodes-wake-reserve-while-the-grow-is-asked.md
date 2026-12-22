# ADR 0167: A VM asleep on the node's disk is a snapshot whose Machine is ended, its Pod's memory request shrinks in place, and a wake restores at once on the node's wake reserve while the grow is asked

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

ADR 0118 item 2 gives a Sandbox two sleep depths, in memory and on the node's disk, and says the second shrinks the Pod's memory request by in-place resize, that a wake does not wait for the grow but runs on a wake reserve the kubelet holds back, that a `Deferred` grow is retried, that a short reserve moves the longest-sleeping VMs a depth down, and that an `Infeasible` grow makes the Sandbox `Suspended`. Stage 1 (garamsh/mica#1088) built the memory depth in `mica-node`. The runtime API's release 3 has Snapshot Machine, Restore Machine and Delete Snapshot (RA-32 to RA-34); a restore makes a new Machine under an identifier the client chooses and takes no cgroup (RA-161). This ADR settles how `mica-node` keeps the disk depth (garamsh/mica#1089).

Alternatives:

- **Keep the snapshotted Machine paused and only shrink the request** — rejected. The VMM's memory would stay resident, so the shrink would tell the scheduler of memory the node does not have.
- **Restore under the container's own Machine identifier** — rejected. Delete Machine and Restore Machine under one identifier race with the runtime's memory of the request ID (ADR 0164), and a restart between the two would leave the node agent unable to tell which Machine it holds.
- **Wait for the grow before the VM runs** — rejected by ADR 0118 item 2: a Deferred grow can wait without end.
- **Change the request on a Pod of several containers** — rejected for now. The VM's memory is the Pod's, and choosing which container gives it up has no right answer; such a Pod stays at its request.

## Decision

1. **To the disk.** `mica-node` moves a VM to the disk when it has been paused in memory for `--disk-after` (0 is never) or when the wake reserve runs short (item 4): Snapshot Machine of the paused Machine as `<container>-s<n>`, then Stop Machine and Delete Machine. The snapshot, its digest, the Machine's memory and network policy are in the node agent's records (`state.json`), so the depth outlives a restart, and a move a restart cut short is finished on the next pass. The Sandbox's `mica.garam.sh/Sleep` is `True` with reason `NodeSnapshot`, its time when the VM first slept; `mica.garam.sh/GuestReady` is left as written, since the guest did not change.
2. **The wake.** Any wake (a node API call, an exec, a wake-port connection) restores the snapshot as the new Machine `<container>-r<n>` with the recorded network policy, under a new request ID each attempt, and the container's records follow the new Machine; the earlier snapshot is deleted once no record needs it. The Machine a restore was asked to make is recorded first, so a wake after a restart adopts it instead of making a second. A kill of a container on the disk stops it without a Machine, and its delete deletes the snapshots.
3. **The shrink.** While a VM is on the disk, `mica-node` patches its Pod's `resize` subresource, setting the container's memory request to `--disk-sleep-memory` (16Mi), when the Pod has one container, its memory request is above that, and its memory resize policy is not `RestartContainer`. A resize the API server refuses (a QoS class change, as in a Guaranteed Pod) is recorded and not asked again; the Pod keeps its request.
4. **The wake reserve.** A restored VM whose Pod was shrunk runs at once and counts its memory against `--wake-reserve`, the memory the kubelet's reserved memory holds back for wakes on this node, until the grow back to the recorded request is in effect. While the VMs on the reserve hold more than it, `mica-node` moves the longest-sleeping VMs paused in memory, and in no use, to the disk until the memory they free covers the VMs over it; a covered VM moves no other. A `Deferred` grow is left to the kubelet's retries; an `Infeasible` grow sets the Sandbox's `spec.operatingMode` to `Suspended`, once.
5. **Permissions.** The node agent's ServiceAccount needs `patch` on `pods/resize` and `patch` on `sandboxes` of `agents.x-k8s.io` besides what ADR 0118 already gives it.

## Consequences

- The depth is the node agent's alone: the controller and the Sandbox resource do not change, and the Sleep condition's reason is the one sign of it.
- A restored VM's VMM runs outside its Pod's cgroup until Restore Machine takes one (garamsh/mica#1195), so the kubelet's accounting misses its memory; the wake reserve is sized for that window.
- Until a Suspended Sandbox keeps its VM's memory and root disk (garamsh/mica#1090), an Infeasible grow loses them.
- A Pod of several containers, or one whose memory resize restarts the container, sleeps on the disk at its full request.
- The disk wake's time is measured by mica-bench (garamsh/mica#1196) against ADR 0118 item 17's 500 ms.

## Signs the decision was wrong

- A disk wake on a bot node takes well over 500 ms because Restore Machine of a new Machine costs more than resuming one would.
- Grows stay Deferred for long on busy nodes, so the reserve runs short and the longest sleepers move to the disk again and again.
- Most workspace Pods are Guaranteed, so the shrink is refused on nearly every Pod and the depth frees no schedulable memory.

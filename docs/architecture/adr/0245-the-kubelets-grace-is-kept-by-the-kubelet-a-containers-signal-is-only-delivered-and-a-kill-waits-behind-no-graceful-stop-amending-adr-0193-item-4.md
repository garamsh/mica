# ADR 0245: the kubelet's grace is kept by the kubelet: a container's signal is only delivered, and a kill waits behind no graceful stop (amending ADR 0193 item 4)

> Status: accepted
> Date: 2026-12-27

## Context

The node agent answered the kubelet's SIGTERM of a container with a Stop container of a grace of its own, 30 seconds. `micad` holds the Machine while a stop waits, so the Stop container that the SIGKILL became waited for it, a Pod whose process ignored SIGTERM took 30 seconds to end whatever its grace period (garamsh/mica#1384), and a second container got its SIGTERM only after the first one's stop.

Alternatives: the node agent signalling the process before the SIGKILL's Stop container, which lets the kill overtake the other containers' SIGTERM and leaves what a killed process started in a PID namespace the Pod shares; and `micad` not holding the Machine while a Stop container waits, which changes the locking of every call for a wait no caller of ours needs.

## Decision

1. For a signal other than SIGKILL, `mica-node` signals the container's `entrypoint` and waits for nothing. Stop container is the SIGKILL's, with no grace.
2. The Guest Agent's stop kills the container's cgroup once its process has ended, and a SIGKILL of a container that has exited reaches the guest, so ADR 0193 item 4's "every process of the container's cgroup" holds in a shared PID namespace.
3. A Stop of a Machine with no grace ends the wait of a Stop that runs with one.

## Consequences

- A container ends when the kubelet's grace says, not before nor after.
- A caller of the shim API that sends SIGTERM and no SIGKILL, unlike the kubelet, has a process that ignores it run on.
- A process that ends on its own in a shared PID namespace can leave others until a SIGKILL or the container's deletion.
- A Stop with no grace on a Machine with claim volumes can still be given one, for the guest to write them out ([ADR 0221](./0221-a-claim-reaches-a-vm-as-one-disk-image-file-in-the-claims-filesystem-attached-at-boot-under-a-lock-with-a-generation-a-snapshot-must-match-amending-adr-0193-item-7-and-adr-0187.md)).

## Signs the decision was wrong

- A Pod outlives its grace period.
- A restarted container finds its port or file held by a process of the one before.

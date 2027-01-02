# ADR 0189: A wake port is a node port a Pod's annotation pairs with a guest port, served by the node agent, and a port two Pods name stays with the Pod it serves, amending ADR 0118 item 2

> Status: accepted; item 1 amended by [ADR 0266](./0266-the-node-ports-of-wake-ports-are-chosen-from-a-range-the-operator-sets-amending-adr-0189.md)
> Date: 2026-12-20

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2 has the node agent resume a VM "when traffic reaches it", without saying where that traffic arrives or who names it. garamsh/mica#1186 built it as the Pod annotation `mica.garam.sh/wake-ports`, and no ADR recorded the annotation, so the later-fix list of garamsh/mica#868 asks for one. That list also found that a port two Pods name went to the one whose namespace and name sort first, so a Pod made later took a port from a Pod already served on it, closing its listener under its open connections.

A Pod's `hostPort` does not serve: a CNI's portmap passes it to the Pod's own address, where no VM listens, and a paused VM answers nothing that would wake it.

## Decision

1. **A Pod names its wake ports in an annotation.** `mica.garam.sh/wake-ports` holds comma-separated `nodePort:guestPort` pairs, such as `30080:8080`. The node agent reads it once per Pod uid.
2. **The node agent serves them.** For each running VM the node holds, it listens on each node port at `--wake-host` (every address of the node when empty), holds each connection while it wakes the VM from memory or the node's disk, and then passes it to the guest port at the VM's address. An open connection is a use of the VM, so the idle pause leaves it running. A port whose VM stops or whose Pod leaves is closed.
3. **A port two Pods name stays with the Pod it serves.** While that Pod still names the port and its VM runs, a Pod made later naming the same port does not take it, whatever its name; among Pods naming a port not yet served, the first by namespace and name takes it. Each Pod left without the port is logged with the Pod that keeps it.

## What this amends

- ADR 0118 item 2's "when traffic reaches it" reads: when a connection reaches a node port the Pod's `mica.garam.sh/wake-ports` annotation names.

## Consequences

- Who may name a node port is whoever may write a Pod's annotations in its namespace; the node agent checks no ownership of a port beyond item 3, and a port another process on the node holds is logged and not served.
- A Pod that loses the contest has no wake port and no event saying so, only the node agent's log.

## Signs the decision was wrong

- Pods of different tenants contest the same node ports often enough that the port must be allocated by the cluster, like a Service's `nodePort`, rather than named by the Pod.
- Operators expect the later Pod to win, as a moved workload would, and ask for a replaced Pod to take its predecessor's ports at once.

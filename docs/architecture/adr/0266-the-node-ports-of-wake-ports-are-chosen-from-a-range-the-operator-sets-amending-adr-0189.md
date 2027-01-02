# ADR 0266: The node ports of wake ports are chosen from a range the operator sets, amending ADR 0189

> Status: accepted
> Date: 2027-01-02

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0189](./0189-a-wake-port-is-a-node-port-a-pods-annotation-pairs-with-a-guest-port-served-by-the-node-agent-and-a-port-two-pods-name-stays-with-the-pod-it-serves-amending-adr-0118-item-2.md) item 1 has a Pod name `nodePort:guestPort` pairs and states no range for the node port. A Kubernetes Service of type `NodePort` takes its node port from a range the operator sets, 30000-32767 by default.

## Decision

The node ports of `sandbox.garam.sh/wake-ports` are chosen from a range the operator sets: `mica-node`'s `--wake-port-range`, the chart's `node.wakePortRange`, 30000-32767 by default. A value that names a node port outside it has none of that Pod's wake ports served, and the node agent says why as it does for a value that is not `nodePort:guestPort` pairs.

## Consequences

- A Pod that names a node port outside the range has to name one inside it, or the operator has to set another range.
- An operator whose callers use other node ports sets one range that holds them all.

## Signs the decision was wrong

- Operators ask for several ranges, or for a range of a namespace's own.

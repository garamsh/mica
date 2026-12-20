# ADR 0200: The client's own TCP connection from the node to a Machine, marked with the runtime's client mark, is admitted ahead of the Machine's ingress policy, amending ADR 0012

> Status: accepted
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0198](./0198-a-pods-port-forward-reaches-its-vm-through-the-node-agent-which-serves-each-declared-tcp-port-on-localhost-in-the-pods-network-namespace.md) has `mvm-node` pass a Pod's port-forward, and [ADR 0189](./0189-a-wake-port-is-a-node-port-a-pods-annotation-pairs-with-a-guest-port-served-by-the-node-agent-and-a-port-two-pods-name-stays-with-the-pod-it-serves-amending-adr-0118-item-2.md) a wake port, to a port of the Pod's VM by dialing the VM's address from the node. Under [ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md) that connection leaves by the Machine's tap through the output hook, where the inet table's output chain jumps to the Machine's ingress chain, which returns replies and what the ingress policy admits and drops the rest. `mvm-node` creates a Pod's Machine with no network policy, so its ingress admits nothing, and every new connection of the node agent to it is dropped. On garam-dev with mvmd v0.1.0-dev.17 the node agent's dial to a workspace's declared port 7700 ended in `i/o timeout` while the guest listened on it.

The runtime documents a way for the host to be admitted: its traffic to a Machine leaves from the gateway, so an ingress rule for the gateway admits it. That admits every process of the node and needs the client to know the gateway address, which the runtime API does not report, and to own the Machine's ingress policy beside whoever else sets it.

## Decision

1. **The runtime names a client mark.** `lib/runtimeapi/v1alpha2.ClientConnectionMark`, `0x2000`, is the socket mark (`SO_MARK`) of a client's own connection to a Machine.
2. **The node admits it ahead of the ingress policy.** The inet table's output chain accepts a TCP packet that leaves by one of the daemon's taps and whose mark holds every bit of the client mark, after the VMM users' drop ([ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md)) and before every Machine's jump to its ingress chain. Its replies are admitted as every reply is. Nothing else changes: UDP, ICMP and an unmarked connection still meet the Machine's policy, and the forward path, which carries another Machine's or an outside host's traffic, never meets this rule.
3. **The node agent marks the connections it passes to a VM.** `mvm-node` sets the mark on the socket of each dial to a VM's port, which it makes only for a port the Pod declares or its wake-port annotation names. A node agent that cannot set it, lacking `CAP_NET_ADMIN`, warns once and dials unmarked.

## Consequences

- A Pod's port-forward and its wake ports reach its VM whatever the Machine's ingress policy says, and only at the ports the node agent serves for the Pod.
- Setting a socket mark takes `CAP_NET_ADMIN` in the node's network namespace, so only a privileged process of the node, which could change the table itself, can make a connection this rule admits.
- The mark is a bit another program of the node may also use. A program that sets bit `0x2000` on its own TCP to a Machine's address is admitted, and one that routes by a fwmark covering it reroutes the node agent's connections.
- A desktop or single-host client that admits the host by an ingress rule for the gateway keeps working; the rule is not needed for the client's marked connections.

## Signs the decision was wrong

- A node's CNI or another agent uses bit `0x2000` of the mark, so the node agent's connections are rerouted or another program's are admitted.
- A Machine needs to refuse a port-forward of a port its Pod declares, which this rule cannot express.

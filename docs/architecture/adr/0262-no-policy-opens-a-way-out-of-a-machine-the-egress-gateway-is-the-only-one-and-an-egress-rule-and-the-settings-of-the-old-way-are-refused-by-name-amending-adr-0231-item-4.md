# ADR 0262: No policy opens a way out of a Machine: the egress gateway is the only one, and an egress rule and the settings of the old way are refused by name, amending ADR 0231 item 4

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Decided for garamsh/mica#1558.

## Context

- [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md) item 6 ends the direct way out of a Machine, for MICA v0.5.0. Its reason was what the gateway could not carry. The gateway carries any TCP protocol now ([ADR 0231](./0231-a-workspace-reaches-the-internet-and-its-app-connections-through-the-gateway-which-takes-its-other-tcp-amending-adr-0173-items-2-3-and-6.md)), for a program that knows no proxy too.
- Two ways stayed open. A Machine's policy could name a destination (`NetworkPolicy.egress`), on a node without a gateway and, without `network.gateway.tcp_port`, on one with it. And micad gave what left that way the node's address, except towards `network.no_masquerade`, and kept it from private ranges, except `network.allow_prefixes`.
- The node agent sends no egress rule. `mica plugin build` did: its builder VM had one that reached every address ([ADR 0185](./0185-mica-plugin-build-runs-its-builder-vm-on-a-nodes-runtime-api-fenced-by-a-deadline-of-its-own-superseding-adr-0152-item-2.md) item 1).
- [ADR 0156](./0156-the-runtime-api-numbers-its-requirements-has-releases-within-a-version-reported-by-runtime-info-and-retires-a-deprecated-element-only-in-a-new-version.md) item 4 lets only a new version retire an element. `v1alpha2` is an alpha, and its callers are in this repository. A new version would change every call for one field that nobody may use.

## Decision

1. **The gateway is the only way out of a Machine.** micad's rules open none. A Machine's packet is a reply, or goes to the gateway, or is dropped. On a node whose configuration names no gateway it reaches nothing: no address on the internet, none of the node, and no other Machine.
2. **An egress rule is refused, in `v1alpha2` from release 27.** Create Machine, Restore Machine and Set network policy reject a policy with one as invalid. The answer names where a destination is allowed instead: the table of the node's egress gateway, which for a workspace is its `EgressPolicy`. The field stays in the protocol, marked deprecated, so that a caller of an earlier release gets this answer and its rule is not dropped unread. This departs from ADR 0156 item 4 for this one element of an alpha.
3. **The settings of the old way are refused by name.** micad does not start with `network.no_masquerade` or `network.allow_prefixes`, and names the one that is set. `network.gateway` needs `tcp_port`: without the listener, TCP to other ports would have nowhere to go.
4. **So does the chart.** It refuses `gateway.transparent.tcpPort: 0`, a `gateway.image.tag` it cannot read as `v0.1.0-dev.8` or later, and the two settings above in a handler's `config`, each with what to do.
5. **A Machine's record of an earlier release loses its egress rules when micad starts.** micad writes the Machine's identifier and how many there were to its log. Nobody asked at that moment who could be told, and a micad that refused to start for one old record would take every Machine of its node down.
6. **`mica plugin build` takes a gateway of its own.** `--egress-control` names the control socket of a sluice, and `--egress-listen` the address the node's micad sends its VMs to. The build makes its VM the gateway's one workspace, on the internet, and takes it back with the VM. A gateway's table is set whole, so the build refuses one that serves something already. Without the two flags the builder VM reaches nothing, which is enough for a Feature that downloads nothing.

## Consequences

- What a computer may reach is in one place, the gateway's table, and each request it makes is in the gateway's records.
- UDP other than DNS, ICMP and IPv6 leave no Machine. On a cluster they did not before.
- A host that runs micad alone, with no gateway, has Machines without a network out. `docs/operations/install.md` says how to start one.
- Two Machines of a node do not reach each other by address. A service that a workspace offers is reached through the node agent, as before.
- A plugin's Feature downloads through the gateway, so it uses TCP and the node's names, and no address inside the installation.
- An operator who set one of the refused values changes it before the upgrade. `docs/operations/cluster-upgrade.md` lists them.

## What this amends

- ADR 0231 item 4: the listener for other TCP is no longer optional. "Unset, TCP to another port follows the Machine's policy" has no case left.
- [ADR 0011](./0011-each-machine-gets-a-routed-tap-and-addresses-micad-assigns.md) "Leaving the node, both families masqueraded", [ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md) "Leaving the node" and the egress half of "The policy", and [ADR 0061](./0061-a-machine-owns-routed-prefixes-accepted-as-source-only-from-its-tap-and-governed-by-its-policy.md)'s masquerade of a routed prefix: nothing a Machine sends leaves the node by itself.
- [ADR 0013](./0013-a-network-policy-is-an-allow-list-of-address-protocol-and-port-rules.md): a policy is one list, ingress. Its "DNS" has no case left: the gateway answers.
- [ADR 0049](./0049-traffic-to-a-configured-no-masquerade-prefix-keeps-the-machines-source-address-and-runtime-info-reports-the-machine-prefixes.md) items 1 to 4 and [ADR 0114](./0114-micads-own-table-drops-a-machines-new-connections-to-private-shared-and-link-local-ranges-except-what-the-node-knows-and-network-allow-prefixes-opens-more-amending-adr-0012.md) whole: superseded. ADR 0049 item 5, `machine_prefixes`, stands. The private ranges are the gateway's to refuse (ADR 0231).
- [ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) item 2 and [ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 3: the direct exception has ended, as ADR 0219 item 6 decided.
- ADR 0156 item 4, for `NetworkPolicy.egress` alone.
- ADR 0185 item 1: the builder VM has no egress policy.

## Alternatives rejected

- **An egress rule is taken and ignored.** Who wrote it believes a destination is open, or that the rest is closed because of it. Neither can be seen from the answer.
- **An egress rule is carried out by the gateway.** micad would write a second table beside the node agent's, by address, where the gateway's rules are names.
- **The field is removed.** A caller of an earlier release would send bytes that nobody reads, and get a Machine it did not ask for.
- **A version `v1alpha3`.** See the context. A beta has ADR 0156's rule unchanged.
- **The builder VM's own traffic is let out by a rule of micad.** It is the last user of the direct way, and would keep all of its code.
- **`mica plugin build` starts the gateway itself.** mica would need the gateway's program and the right to run it, and it runs as a user who may open micad's socket and nothing more.
- **A build adds its VM to the table of a cluster node's gateway.** The node agent writes that table whole every few seconds, and the two would take each other's VMs out.

## Signs the decision was wrong

- Operators ask for a destination that is not TCP.
- Plugin authors build without the two flags and read the failed download as a fault of the network.
- Somebody needs two Machines of a node to talk to each other by address.

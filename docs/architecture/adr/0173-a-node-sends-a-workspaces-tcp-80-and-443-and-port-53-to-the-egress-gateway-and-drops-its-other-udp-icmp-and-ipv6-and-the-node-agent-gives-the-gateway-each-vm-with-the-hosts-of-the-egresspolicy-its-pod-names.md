# ADR 0173: A node sends a workspace's TCP 80 and 443 and port 53 to the egress gateway and drops its other UDP, ICMP and IPv6, and the node agent gives the gateway each VM with the hosts of the EgressPolicy its Pod names

> Status: proposed; items 2 and 3 amended, from v1.0.0, by [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md); items 2, 3 and 6 amended by [ADR 0231](./0231-a-workspace-reaches-the-internet-and-its-app-connections-through-the-gateway-which-takes-its-other-tcp-amending-adr-0173-items-2-3-and-6.md); item 1 amended by [ADR 0260](./0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md); item 3 amended by [ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 7 decided that the gateway takes every way out of a workspace: ports 80 and 443 intercepted by Host and SNI, DNS, the proxy, and UDP, QUIC, ICMP and IPv6 dropped. Item 6 made the policy a resource of our own, `EgressPolicy`. The gateway is sluice ([ADR 0151](./0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)). garamsh/sluice#3 gave it transparent listeners for 80 and 443 and a DNS listener, each at its table's listen address on a port its caller picks, and left the host's firewall rules that send a workspace there, and the reading of `EgressPolicy`, to micad (sluice ADR 0003 and ADR 0007, garamsh/sluice at commit `d811f35d613663e557c5163d2e3f73d0b4502faf`). The gateway knows nothing of Kubernetes; it takes a table over its control API.

Until now a workspace's Machine on a cluster had the policy the node agent gives it, none, and so no way out at all.

Alternatives:

- **The gateway's ports as a Machine's policy rules, which the node agent writes** — rejected. A policy is an allow-list of addresses and ports ([ADR 0013](./0013-a-network-policy-is-an-allow-list-of-address-protocol-and-port-rules.md)); it cannot send a packet elsewhere, and a client that sets a policy would have to repeat the gateway in it.
- **Translate each Machine's ports in rules of its own** — rejected. The gateway is the node's, the same for every Machine, so one set of rules over every tap does it, and a Machine's own rules only name the chain.
- **The EgressPolicy chosen by a label selector, as a NetworkPolicy chooses Pods** — rejected. Two policies could select one Pod and would need a merge rule; one name in one annotation has one answer.
- **The annotation passed in the container's spec, as `mica.garam.sh/probes` is ([ADR 0170](./0170-a-workspaces-probes-are-the-pod-annotation-mica-garam-sh-probes-which-containerd-passes-into-the-containers-spec-and-the-node-agent-gives-the-pods-machine-amending-adr-0155-item-3.md))** — rejected. The table is set after the VM runs and again whenever a policy changes, so nothing waits on the API server at create; and a second `pod_annotations` entry in every handler's containerd configuration buys nothing.

## Decision

1. **The node's network names the gateway.** micad's `network.gateway` gives an IPv4 address of the node the gateway listens on, the ports of its HTTP, TLS and DNS listeners, and its other TCP ports a Machine reaches at that address (its proxy and LLM listener). It needs a node that serves IPv4. Absent, nothing below applies, as before.
2. **micad's table sends a Machine's TCP 80 and 443 and its UDP and TCP 53 to the gateway.** A prerouting chain of the inet table translates the destination of what comes in on any tap, whatever address it was sent to, to the gateway's address and the listener's port; the reply comes back from the address the Machine asked.
3. **One chain before each Machine's policy.** A Machine's packets meet the chain `gateway` in the forward and input paths before its egress chain: it admits the gateway's ports at its address, and drops every IPv6 packet, the rest of the Machine's UDP, QUIC's included, and its ICMP. What remains, TCP to another port, follows the Machine's policy, so a client may still allow a direct TCP destination; the node agent sets no policy, so on a cluster nothing remains. The neighbour discovery a Machine needs is admitted before the chain, as before. The gateway's address is among the destinations the private-range drop leaves open ([ADR 0114](./0114-micads-own-table-drops-a-machines-new-connections-to-private-shared-and-link-local-ranges-except-what-the-node-knows-and-network-allow-prefixes-opens-more-amending-adr-0012.md)).
4. **`EgressPolicy` is namespaced and holds names only** (amending ADR 0118 item 6, whose secret bindings by Secret name and model limits move to the routes of garamsh/mica#1147). `mica.garam.sh/v1alpha1`, its spec `hosts`, the destinations a workspace may reach in the grammar of the gateway's table (a lowercase DNS name, `*.` for the names below it, `:<port>` for a port other than 443), and `routes`, the names of the model and API routes it may use, which garamsh/mica#1147 defines. It names no address and no `Secret`. Its CRD is `lib/workspaceapi/egresspolicies.yaml`, which the install bundle carries.
5. **A Pod names its policy in the annotation `mica.garam.sh/egress-policy`**, an EgressPolicy of the Pod's own namespace. A Pod without it, or naming one its namespace does not hold, or one with a host the gateway's grammar refuses, reaches no host.
6. **The node agent sets the gateway's table.** With `--egress-control`, `mica-node` lists the cluster's EgressPolicies and, for each VM it runs, puts in the table a workspace whose id is the Pod's uid, whose source is the VM's IPv4 address, and whose hosts are its policy's. The table's listen address is `--egress-listen`; its forbidden prefixes are `--egress-forbidden` and the Machine prefixes each handler's micad reports. It sets the table when it changes and when the gateway holds none, every 5 s; a list that fails leaves the gateway's table as it was. A VM micad does not run, such as one asleep on the node's disk, is left out until it runs again. Routes are not given to the gateway until #1147 defines them: no secret binding is put in the table.

## Consequences

- A program in a workspace leaves through the gateway whether or not it uses the proxy, and reaches only the names its EgressPolicy allows; a name the policy does not allow is not resolved.
- A Claude subscription's traffic stays a tunnel the gateway does not open, because the table binds no secret to any host; garamsh/mica#1147 adds the bindings of the routes, for API keys only.
- The gateway release MICA pins, `v0.1.0-dev.2`, predates the transparent and DNS listeners (sluice's commit `9a744d4e58a55f89b3fae1cfa66d46dae81598ea` and later); a node turns `network.gateway` on with a sluice release that has them, and the pin moves when sluice tags one.
- A woken VM's address reaches the gateway within one interval; until then its connections are refused.
- The node agent needs `list` on `egresspolicies` and `get` on `pods` cluster-wide; the install bundle's role (garamsh/mica#1112) grants them.

## Signs the decision was wrong

- Workspaces need UDP other than DNS, such as QUIC to a host the gateway allows, often enough that dropping it breaks them.
- Two workspaces of one namespace need policies that differ by one host so often that whole policies per Pod multiply.
- The interval leaves a woken workspace without a way out long enough that callers notice.

# ADR 0219: sluice is a part of MICA, installed with it, and the door of each box we close, not a layer under everything, amending ADR 0081 item 2, ADR 0151 items 2 and 7 and ADR 0173 items 2 and 3

> Status: accepted; "v1.0.0" in it means MICA v0.4.0 ([ADR 0224](0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md))
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

The owner decided this on 2026-12-22, as part of the v1.0.0 design ([v1.md](../target.md)).

The egress gateway was part of MICA ([ADR 0083](./0083-the-egress-gateway-is-a-host-service-mica-starts-and-manages-puts-in-a-short-lived-token-where-the-provider-issues-one-and-substitutes-only-in-headers-unless-a-secret-opts-in-to-the-body-or-query-amending-adr-0081.md)), then a program of its own repository, sluice, that a desktop takes without micad ([ADR 0151](./0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md), which withdrew the gateway as a part of MICA that [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) had kept). On a cluster MICA's chart installs it today, one for each node, with its values under `gateway.` in the chart. One host without Kubernetes is not built.

A first form of the v1.0.0 design made sluice a layer under everything, the only way out to the network for every body, computer and device. A layer cannot do that: a phone or a robot uses its own network, which nothing of ours sits on. A layer is also one more product for a person to install.

## Decision

1. **sluice is a part of MICA.** Who installs MICA gets sluice with it, on a cluster and on one host, and sets it in MICA's own configuration. Its code, control API and sealed format stay in [garamsh/sluice](https://github.com/garamsh/sluice), and MICA pins one release of it, as ADR 0151 items 1 and 2 have it.
2. **It is the door of each box we close.** A box is something we close so that nothing in it reaches a network except through its sluice: a MICA computer, or an OS sandbox around a plugin or a command. A computer is closed by its VM, and the node sends its traffic to the gateway and drops the rest.
3. **What is not in a box has no sluice.** A phone's or a robot's own network use, and that of a person's own PC outside a sandbox, is not limited, seen or recorded by us. The documents for users say so where such a device is attached.
4. **One process for each host or node serves all computers**, each with its own socket or VM address, rules, keys and records. Adam runs a sluice of its own on a PC, beside MICA's where both are there: their versions, keys and restarts stay independent.
5. **A body in a cluster uses the node's sluice**, which MICA's chart installs. Each of its plugin containers reaches it through a Unix socket mounted only in that container, and what a plugin may reach is decided by that socket. These boxes are Adam's ([boxes.md](https://github.com/garamsh/adam/blob/dev/docs/architecture/boxes.md)), and this isolation is not tested.
6. **The direct TCP exception ends in v1.0.0.** sluice then carries any TCP protocol through a tunnel to a named address ([garamsh/sluice#51](https://github.com/garamsh/sluice/issues/51)), and the tunnel works for a program that knows no proxy: the node sends the named port to the gateway, which knows the destination from the name it answered in DNS or from the address. So the reason for the exception, what the gateway cannot carry, is gone, and a box with a second way out is not closed. Until sluice has that, the direct exception stands. UDP stays dropped.
7. **The chart's `gateway.enabled` goes in v1.0.0.** A box without a door is not one of our products. A computer that shall reach nothing has an empty policy. Until then the switch stays as it is.
8. **On one host, sluice's settings are a part of MICA's own configuration file**, with the same meanings as the chart's `gateway` values. The file's form belongs to [#1086](https://github.com/garamsh/mica/issues/1086).

## What this amends

- [ADR 0151](./0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md) item 7, "on a desktop micad provides nothing; garam takes sluice": sluice is installed with MICA wherever MICA is, and the body's sandbox on a PC takes its own as a part of Adam ([ADR 0217](./0217-the-desktop-os-sandbox-belongs-to-adam-engine-plugins-move-to-adams-images-and-mcp-is-an-adapter-at-the-computer-contracts-edge-amending-adr-0123-adr-0124-items-2-7-and-9-and-adr-0183-item-1.md)). Item 2, "a host installs sluice's from sluice's release": on one host MICA's installation brings it. The rest of ADR 0151 stands: the code is sluice's and micad holds none.
- [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 1, as ADR 0151 item 7 reads it: the same.
- It adds to [ADR 0216](./0216-one-host-without-kubernetes-serves-the-computer-contract-and-takes-a-sandbox-object-and-emulates-no-kubernetes-amending-adr-0118-items-1-and-5-and-adr-0124-item-7.md) that one host's installation holds sluice.
- [ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) item 2, "Direct egress is an explicit exception": from v1.0.0 a Machine's spec opens no way past the gateway (item 6), and item 14's direct exception for what a tunnel cannot carry goes with it.
- [ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 2: the node also sends a named port to the gateway (item 6). Item 3, "a client may still allow a direct TCP destination": from v1.0.0 it may not (item 6). Its drops of UDP, ICMP and IPv6 stand.

[ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mica-egress-opens-it-amending-adr-0081-item-6.md) stands unchanged.

## Consequences

- A fault or a break-in in one sluice touches all boxes of that machine. That is the price of one process.
- A key inside a raw TCP protocol sits in the computer, since a tunnel cannot put it in. A captured engine can send the person's login to any host it is allowed.
- When a sluice is down, nothing leaves the boxes it serves, and local work goes on. The product it belongs to starts it again.
- From v1.0.0 a client that opened a direct TCP destination names that address to sluice instead.
- Work in sluice this needs: a tunnel for any TCP protocol to a named address, for a program that knows no proxy too, a write token for a place given out only after a person's yes, once and for a short time, a plugin of a body as a workspace of its own, a WebSocket with a key put in (today it answers 501, and realtime models need it), and running as a part of Adam on a PC, which then writes its table and seals its keys.
- The form of MICA's configuration file on one host is not decided here.

## Signs the decision was wrong

- A protocol a box needs cannot go through the tunnel.
- Users need what a phone or a robot does on its own network limited or recorded.
- A fault in a shared sluice stops many boxes often enough that operators ask for one each.
- Two sluices on one PC, Adam's and MICA's, confuse the people who set them.

## Options considered

- **sluice as a layer under everything.** It promised what it cannot do for a phone or a robot, and made one more product to install.
- **Keep the direct TCP exception.** A box with a second way out is not closed, and the tunnel removes the reason for it.
- **Keep the chart's switch.** It makes a box without a door.
- **One process for each box.** It would hold the same keys many times and cost memory for every idle box.

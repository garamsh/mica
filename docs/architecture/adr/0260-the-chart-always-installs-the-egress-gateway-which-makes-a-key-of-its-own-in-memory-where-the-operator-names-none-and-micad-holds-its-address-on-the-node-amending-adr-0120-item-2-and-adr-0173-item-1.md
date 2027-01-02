# ADR 0260: The chart always installs the egress gateway, which makes a key of its own in memory where the operator names none, and micad holds its address on the node, amending ADR 0120 item 2 and ADR 0173 item 1

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md) makes sluice the door of every computer, installed with MICA, and ends the chart's `gateway.enabled` in MICA v0.5.0.
- An install with no value set had no such door. The gateway's Pod waited for the Secret `sluice-keys`, which the operator makes, and with `gateway.listenAddress` empty, its default, the node agent gave the gateway no table and micad sent it nothing.
- The Secret holds the X25519 key that the node agent seals each model API's key to ([ADR 0229](./0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md)). Nothing else is sealed to it: the node agent of each node seals to what its own gateway answers, and again within 5 seconds of an answer with another key.
- [ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 1 has `network.gateway` name an address of the node, and nothing made it one. Taken from a handler's own taps, it is there only while a tap of that handler is, and the node has two handlers.
- A private key's value is never in the chart's values, in a release's record or in a log.

## Decision

1. **The gateway is always installed.** `gateway.enabled` is no value of the chart. A values file that sets it, to either value, is refused with what to do.
2. **With no `gateway.keySecretName`, the default, each node's gateway makes a key of its own** when it starts (sluice's `--create-key`), in a volume in memory that it alone mounts. It is written to no disk, and ends with the Pod.
3. **With one, the gateway has the operator's keys and makes none**, as before. Its Pod waits for the Secret.
4. **`gateway.listenAddress` is `10.77.255.1` by default**, outside both handlers' prefixes, and is never empty.
5. **micad makes the gateway's address one of the node's** when it starts. It puts it on the loopback interface, with the host's scope and a label of its own, unless an interface that is no tap has it. It takes off an address of that label that its configuration no longer names. A Machine is never given the gateway's address.

## Consequences

- An install by the documents alone has a door on every computer, and a model API's key works in it with nothing prepared.
- What an operator gets who names a key does not change. Without one, a restart of the gateway leaves a model API's requests refused until the node agent has sealed again, some 5 seconds.
- An install that used the default name `sluice-keys` and names no Secret goes over to keys of its own at the upgrade. Its providers go on working, and its Secret is unused until it is named.
- A key made in memory cannot be put in escrow or be the same on two nodes. Nothing needs it to be.
- An operator whose nodes have to reach a `10.77.255.1` elsewhere names another address. Until then the node answers for it itself.
- A micad that is taken off a node leaves the address on the loopback interface until the node restarts.

## What this amends

- ADR 0120 item 2: the gateway's key is no longer one of the Secrets that the operator has to make.
- ADR 0173 item 1: the address `network.gateway` names need not be one of the node's before.

## Alternatives rejected

- **An install without a named Secret is refused, with the command that makes the key.** It is plain, and everyone who begins has to make and keep a key that protects nothing yet.
- **A gateway that runs without a key until the Secret is there.** A `ModelProvider` would be `Ready` and each of its requests refused, and a second state of the gateway would have to be told apart from a broken one.
- **A key that the chart makes.** Helm keeps what it renders in the release's Secret, and a render without a cluster makes another key each time.
- **A key kept on the node's disk.** It would outlive the Pod for no use, since what is sealed to it is sealed again.
- **The first handler's own gateway address as the default.** It is not on the node while that handler has no tap, and an operator who moves the handler's prefix would move it unawares.
- **The node agent puts the address there.** micad already has the address, the netlink code and the rules that send traffic to it, and a node without the node agent needs the address too.

## Signs the decision was wrong

- Operators read "no key named" as a mistake, or look for the key to back it up.
- The gateway restarts often enough that the seconds without a sealed key are noticed.
- Installs collide with `10.77.255.1`.

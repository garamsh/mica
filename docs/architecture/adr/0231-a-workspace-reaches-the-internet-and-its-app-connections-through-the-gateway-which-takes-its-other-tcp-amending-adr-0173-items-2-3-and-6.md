# ADR 0231: A workspace reaches the internet and its app connections through the gateway, which takes its other TCP, amending ADR 0173 items 2, 3 and 6

> Status: accepted; item 4 amended by [ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md); items 2 and 5 amended by [ADR 0263](./0263-a-nodes-service-is-reached-at-a-stated-address-a-policy-and-the-installation-name-it-by-address-and-port-and-the-node-agent-tells-the-gateway-its-own-node-api-amending-adr-0173-item-4-and-adr-0231-items-2-and-5.md)
> Date: 2026-12-26

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

The sandbox capabilities specification, at `v1.0.0-rc.8`, which MICA implements here, gives `EgressPolicy` two fields beside `hosts` and `routes`: `internet`, which lets a workspace reach every public address over TCP but port 25, and `connections`, apps a user connected, each with its `name`, `hosts` and an optional `pathPrefix`. It announces the first as `internet-egress/v1`. Under [ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) a workspace's TCP to another port follows its Machine's policy, past the gateway, so the gateway could not hold such a port to the same address check.

sluice gives its table the fields `internet`, `internal` and `workspacePrefixes`, and a transparent TCP listener, `--transparent-tcp-port`, which reads where a redirected connection was going.

Alternatives:

- **Let a workspace on the internet leave by its Machine's policy** - rejected. The node would check addresses a second time, without the names, and a name that resolves to an inside address would be reached.
- **Take a workspace's internal destinations from its `hosts` alone** - rejected. Whoever writes a policy in a namespace would open the installation's own network.
- **Announce `internet-egress/v1` wherever egress is served** - rejected. Without the installation's own ranges the gateway cannot tell them from the internet, and a gateway release without the listener serves only ports 80 and 443.

## Decision

1. **The node agent gives the gateway each workspace's `internet` and connections.** A workspace is on the internet when its policy sets `internet` and the installation names its own ranges, `--egress-forbidden` (the chart's `node.egressForbidden`). Those ranges are the table's `forbidden`, and the Machine prefixes each handler's micad reports are its `workspacePrefixes`, which no list opens.
2. **Internal destinations are the installation's.** `--egress-internal` (`node.egressInternal`) names them, each `name:port`. A workspace's `internal` holds those its own policy's `hosts` name exactly, an entry without a port standing for 443. A wildcard, `internet` and `connections` open none. A destination named twice is refused at start.
3. **A connection is a secret of the token broker** ([ADR 0174](./0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md)), bound under `{sandbox-route:<name>}`, its hosts added to the workspace's. The secret's name in the table comes from the whole connection, so two policies' connections of one name with other hosts stay apart. A workspace with no Sandbox and principal has the hosts and no binding. A name that both `routes` and `connections` hold binds nothing.
4. **The node sends a Machine's other TCP to the gateway** (amending ADR 0173 items 2 and 3). micad's `network.gateway.tcp_port` is the gateway's transparent TCP listener; set, the prerouting chain translates every TCP destination but port 25 and the gateway's own address to it, and the chain `gateway` drops port 25. Unset, TCP to another port follows the Machine's policy, as before. With or without it, the chain drops every IPv6 packet and every protocol but TCP past the DNS port, and the Machine's egress chain drops what connection tracking finds invalid. With it, the chain also drops the TCP of a connection a Machine opens that was not translated: one another table kept out of connection tracking, one made before `tcp_port` was set, and one to the gateway's address at a port the gateway does not listen on. The translation is of a connection a Machine opens, so the answers of one made to it are left alone.
5. **The capability** (amending ADR 0173 item 6 and adding to ADR 0194 item 6). The chart announces `internet-egress/v1` when egress control is on, `node.egressForbidden` is not empty, `gateway.transparent.tcpPort` is not 0 and `gateway.image.tag` is `v0.1.0-dev.8` or later. `egress/v1` is announced as before. The chart refuses an entry of `node.egressForbidden` that is not a range and one of `node.egressInternal` that is not `name:port`, and restarts the node agent when micad's configuration changes.
6. **A read that fails takes nothing from a running workspace at once** (amending ADR 0173 item 5 and ADR 0174 item 7), since the gateway closes the open connections of a workspace it is no longer given. The node agent reads a workspace's Pod and Sandbox again every 15 seconds, and while a read of them or of its Machine fails what was read last stands for 25 seconds, which with the table's 5 keeps what is taken back within 30. After that the workspace stays in the table with no right. It leaves the table when its Pod or Machine is gone. One whose kept address another workspace is at now is left out, since the gateway refuses a table that gives one address to two.
7. **One workspace's fault is its own.** The node agent checks each workspace's part of the table as the gateway would, and one the gateway would refuse is given no right and logged, so that the table of the others is set.

## Consequences

- A destination of an installation's on a port other than 80 and 443 is reached through the proxy alone, unless sluice's listener takes it.
- A client that gave a Machine a direct TCP destination by its policy loses it on a node with `tcp_port` set: the gateway takes the connection and answers by its table. A connection open when it is set is cut.
- A node agent whose reads fail for longer than 25 seconds takes its workspaces' rights until they succeed, which closes their open connections.
- The gateway is updated with the node agent: an earlier release refuses a table with fields it does not know.
- An installation that names no ranges of its own serves no internet egress, though a policy asks for it.

## Signs the decision was wrong

- Workspaces need UDP, such as QUIC, to reach the internet.
- Installations list their inside names one by one so often that a range of them is wanted.

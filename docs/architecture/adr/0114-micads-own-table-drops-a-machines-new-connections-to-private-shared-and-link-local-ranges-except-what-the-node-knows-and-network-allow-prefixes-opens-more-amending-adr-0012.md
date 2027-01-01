# ADR 0114: micad's own table drops a Machine's new connections to private, shared and link-local ranges except what the node knows, and `network.allow_prefixes` opens more, amending ADR 0012

> Status: superseded by [ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md); it was accepted
> Date: 2026-12-14

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1063, from garamsh/aurora#1106 (Ian's handover comment, 2026-12-13); decided by Orca Leo in the issue body, 2026-12-14.

[ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md) accepts a packet from a Machine only if one of its egress rules matches, and the base chains' policy is accept. A rule of a wide prefix, such as `0.0.0.0/0`, therefore reaches the node's own LAN as well as the internet. On aurora's hosts the only thing that stopped it was the table `naru` the old operating system left, and that blocked 192.168.0.0/24 alone; that table is going away (#866, #867). micad cannot rely on a table it does not own.

Candidates weighed:

- **Leave it to each Machine's policy.** A client that writes `0.0.0.0/0` then opens the operator's network, which the client does not own.
- **A fixed drop with no exception.** It would also drop the Machine's gateway, its resolvers, other Machines on the node and the peer nodes' Machine prefixes (ADR 0049), all inside private space.
- **Drops in the base chains, ahead of every Machine's jump, with the exceptions micad knows and an operator list** — chosen.

## Decision

1. **Two drops for each range, in the inet table's forward and input base chains.** The ranges are 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 and 169.254.0.0/16, and fc00::/7 and fe80::/10, each for a family the node serves. A packet is dropped when it enters from a tap of micad (interface name starting `mcad`), starts a connection (`ct state new`), and has a destination in the range outside every exception. The forward rule applies only to a packet that leaves by an interface that is not a tap, so traffic between Machines and to a Machine's routed prefix (ADR 0061) is untouched; the input rule covers what is sent to the host itself.
2. **They come first.** They are added with the table, before any Machine's jump, so no policy rule opens what they drop. They belong to no Machine and are replaced with the table, in the same transactions as ADR 0012 decides.
3. **Exceptions are what micad knows:** the node's Machine prefixes (which hold the gateway), the IPv4 gateway and fe80::1, the resolvers, the `network.no_masquerade` prefixes (the other nodes' Machine prefixes, ADR 0049), and the operator's `network.allow_prefixes`. A range that one exception holds whole gets no rule. The Machine's policy still decides what reaches an exception.
4. **`network.allow_prefixes` is a list of CIDRs in the node's configuration, empty by default.** Each must be a valid CIDR; a prefix outside the ranges changes nothing. Changing it takes a micad restart, as `no_masquerade` does.
5. **Replies pass.** A packet that is not a new connection is not matched, so the reply of a connection a Machine's ingress policy admitted from a private address still leaves.

## Consequences

- A Machine's `0.0.0.0/0` egress rule reaches the internet and what the node knows, not the operator's LAN or the host's other addresses.
- A node that runs Machines which must reach a private service lists its prefix in `network.allow_prefixes`.
- The input drop closes the host's own addresses to a Machine, as ADR 0012 says, even for a wide egress rule. The gateway stays reachable.
- A destination that is a public address on the host itself is not covered: only private, shared and link-local space is.

## Signs the decision was wrong

- Operators list many prefixes in `network.allow_prefixes`, so the default range is the wrong grain.
- A Machine needs an exception per Machine or per port, so a node-wide list does not fit.
- A site routes public addresses to its LAN, which the drops do not cover.

# ADR 0088: A host forbids every Machine its LAN's prefixes, and a direct egress exception never reaches one, amending ADR 0081 item 2

> Status: retired by PR #1250: mica-hostd's forbidden prefixes were removed with mica-hostd (garamsh/mica#1148); it was accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #968. It adds a limit to item 2 of [ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md), whose body is not edited. The requirement is sauce's, on garamsh/discussions#9 (comment of 2026-12-11T15:20:51Z, item 4): the default bot cluster starts on the home cluster, aurora, and external users' bots must not reach the home network, which is a completion condition of the first release. The means is sauce's decision on #866 (comment 7625721103, 2026-12-11T15:38:29Z and its reading at 15:38:37Z): for the first release the separation is the hosts' firewall alone, mica-hostd's, with no dedicated bridge or VLAN.

## Context

- **What a Machine reaches today.** From a tap, hostd's table `inet naru` drops and counts a Machine's traffic to a network's set and to the management prefix, and accepts the rest of what it sends out of the egress interface, which micad has already passed through the allow-list of the Machine's own `networkPolicy` (ADR 0012, ADR 0013; [naru/host.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/host.md) §Machines). Nothing names the host's LAN: a rule of `0.0.0.0/0` reaches every address of it, the router's included.
- **The egress interface stays on the LAN.** Under the decision on #866 a host's egress interface keeps its existing network, so a Machine's traffic to the internet leaves with the LAN's router as its next hop. What separates the Machines from the LAN has to be a rule on the destination, not a separate link.
- **Two ways out.** ADR 0081 sends a Machine's outbound connections through the egress gateway, which refuses a destination that resolves into one of its table's `forbidden` prefixes (`lib/egressapi.Table`), and keeps the spec's egress rules as direct exceptions past the gateway (item 2). The gateway's list has no source yet, and the direct exceptions have no limit.

## Decision

**Each host is configured with the prefixes no Machine of it reaches, IPv4 and IPv6, such as every prefix of its LAN; its firewall drops a Machine's packets to them, whatever the Machine's policy admits; the egress gateway refuses a destination inside them; and no direct egress exception may overlap one: a create or resume whose egress rule does is refused by the host API and by the Machine API.**

1. **The setting.** `mica-hostd --forbidden-prefix <prefix>`, repeated, each masked, IPv4 or IPv6; a prefix that is not masked is refused at start, since an address mistyped for a LAN must not forbid other than what was meant. It needs `--management-prefix`, since the rule of item 2 lives in `inet naru`, which hostd writes only with it. `GET /v1/host` reports the list as `forbiddenPrefixes`. `mica-orchd --forbidden-prefix` holds the cluster's list for the Machine API (item 4); each host's own list is what its firewall and its gateway enforce.
2. **The firewall.** In `inet naru`, after the rules that drop a Machine's traffic to a network and to management and before `a Machine's egress` accepts it, a Machine's packet to a forbidden prefix is dropped and counted by its own rule, `a Machine to a forbidden prefix`, from the sets `forbidden` (IPv4) and `forbidden6` (IPv6). It holds every Machine of the host, one created before the setting included, since it reads the destination and not the Machine's policy. Traffic to the internet with the LAN's router as next hop passes; the router's own address, inside the LAN's prefix, does not.
3. **The gateway.** hostd gives the gateway the same list as its table's `Forbidden`, so a `CONNECT` to a name that resolves into it is refused and recorded, whatever the Machine's destination hosts say. hostd's setting of the table is #941's.
4. **The direct exceptions (the limit on ADR 0081 item 2).** An egress rule whose prefix overlaps a forbidden prefix, inside it or holding it as `0.0.0.0/0` and `::/0` hold every prefix of their family, is refused: by the host API's create and resume, 422 with the code `egress-forbidden` and the rule's field; by the Machine API's create in both modes, single-host and orch, 422 `egress-forbidden` naming the rule's prefix and the forbidden one (spec release 5, MA-54). A rule outside every forbidden prefix keeps ADR 0081 item 2's meaning. A Machine that needs the internet directly names the internet's prefixes and leaves the LAN's out, or goes through the gateway.

## Options considered

- **A dedicated bridge or VLAN for the egress interface.** It separates the link, not only the destinations, but sauce's decision on #866 leaves it out of the first release; it can be added later and items 1 to 4 still hold beside it.
- **Drop only, refuse nothing.** The firewall alone holds every Machine, but a caller whose rule of `0.0.0.0/0` admits the LAN learns of it only from a connection that times out. Refusing the rule at create says why, and the firewall still holds what an older server or a Machine created before the setting lets through.
- **Refuse only a rule inside a forbidden prefix, and narrow a wider one.** Accepting `0.0.0.0/0` as "everything but the LAN" would make a spec mean something other than what it says, and its read back would not show what the Machine reaches. A rule that holds a forbidden prefix is refused like one inside it.
- **Read the list from the host's own routes.** hostd could forbid the prefixes of the egress interface's own addresses. A LAN can hold more prefixes than the interface's, and a host's other LANs are not on it; the operator names them.

## Consequences

- A host serving other people's Machines sets `--forbidden-prefix` to every prefix of its LAN, and orch's members the union of their hosts' (`docs/operations/install.md`).
- A spec with an egress rule of `0.0.0.0/0` or `::/0` is refused by a server that forbids any prefix of that family; its caller lists the internet's prefixes without the LAN's, or uses the gateway.
- Adding the code is spec release 5. An older member of orch accepts such a rule, and its hosts' firewalls hold the Machine all the same.

## Signs the decision was wrong

- A Machine reaches an address of its host's LAN, by a path no rule here covers (a route the host learns, an address the LAN adds, IPv6 the operator did not list), and a forbidden list kept by hand proves too easy to leave incomplete.
- Callers need direct egress to the whole internet often enough that listing its prefixes without the LAN's is a burden, which a separate egress link would remove.

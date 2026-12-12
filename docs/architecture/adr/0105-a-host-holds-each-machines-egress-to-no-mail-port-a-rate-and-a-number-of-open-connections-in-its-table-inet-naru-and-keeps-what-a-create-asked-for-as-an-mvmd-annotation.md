# ADR 0105: A host holds each Machine's egress to no mail port, a rate and a number of open connections in its table inet naru, and keeps what a create asked for as an mvmd annotation

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #1027, items 1 to 3 of the MVMD Lead's decision in its body, which carries out sauce's decision 3 on garamsh/garam#2502 (the home public IP is protected in the first release). Items 4 (a journal line per finished connection) and 5 (a Machine over its limits is stopped, and orch records `machine.stopped` with the reason `egress-limit`) are not decided here.

## Context

- **Where a Machine's traffic goes.** A Machine reaches the internet through its host's egress gateway, a connection from its tap to `--machine-gateway` port 3128 that the gateway, a host process running as the user `mvm-egress` (`wire.EgressUID`, 6004), carries on from the host's own address; and directly, by an egress rule of its policy, forwarded from its tap out of the egress interface ([ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) item 2). A Machine's gateway hosts may name a port (`smtp.example:587`), and the gateway then tunnels to it.
- **What holds a Machine today.** hostd's table `inet naru` admits a Machine by its address in the set `machines`, drops its traffic to a network, the management prefix and a forbidden prefix, and accepts its traffic to the gateway's port and out of the egress ([ADR 0088](./0088-a-host-forbids-every-machine-its-lan-prefixes-and-a-direct-egress-exception-never-reaches-one-amending-adr-0081-item-2.md)). The table is generated whole, pinned by golden files, and applied by one `nft -f`; the set `machines` is not in hostd's state file but adopted from mvmd's microVMs at start.
- **The decision to carry out** (#1027's body): per Machine, in `inet naru`, TCP 25, 465 and 587 out dropped and counted with no setting to open them; egress at most 20 Mbit/s by default; at most 256 concurrent outbound connections by default; each set per host by flag and per Machine by its spec, lower or higher up to the host's cap. The bandwidth cap shapes and does not stop. Below it the site's VM NIC firewall drops 25, 465 and 587 out of each host and caps the host as a whole (aurora#1105).

## Decision

**hostd's table `inet naru` holds every Machine of the host, before its packets are routed, to no mail port, a rate and a number of open connections; the limits are the host's unless a Machine's create asked for others, which are held to the host's most; and what a create asked for is kept with the microVM as an mvmd annotation.**

1. **Mail ports.** A chain `machine_limits` on the prerouting hook (priority `mangle`, after conntrack) drops and counts a Machine's TCP packet to 25, 465 or 587 from its tap (`a Machine to a mail port`), whether it was going to the egress or anywhere else. On a host with `--machine-gateway`, an `output` chain drops and counts the egress gateway's own packets to those ports, by its socket's user `wire.EgressUID` (`the gateway to a mail port`), so a gateway host with a port does not open them. No setting opens them. The gateway's drop is counted for the gateway, not for the Machine it carried.
2. **Connections.** In the same chain, a Machine's new connection is counted against its address in a dynamic set of conntrack counts, one set for each number some Machine is held to (`conns_<n>`), and dropped and counted past it (`a Machine over its connections`). A connection to the gateway counts as one forwarded by the egress does, since the chain sees both before the route splits them; one Machine's connections through the gateway are its connections to port 3128.
3. **Bandwidth.** In the same chain, a Machine's packets are metered against its address in a dynamic set, one set for each rate (`rate_<mbps>`, its elements lapsing after a minute without a packet), and dropped and counted past the rate with a burst of an eighth of a second at it (`a Machine over its bandwidth`). What is held is what the Machine sends, through the gateway or not; what it receives is not. A dropped packet makes TCP slow down, so the flow is held near the rate, and nothing stops the Machine.
4. **The host's settings.** `--machine-bandwidth` (Mbit/s, default 20) and `--machine-connections` (default 256) are what a Machine is held to when its create asks for nothing; `--machine-bandwidth-max` and `--machine-connections-max` (default the same 20 and 256) are the most a create may ask for. Each is 1 to 1,000,000, and a default above its most is refused at start. They take effect only with `--management-prefix`, as `inet naru` does. `GET /v1/host` reports them as `machineLimits` (`default`, `max`), absent on a host that writes no `inet naru`.
5. **A Machine's own.** The host API's create takes `egressLimits` (`bandwidthMbps`, `connections`); a field absent or zero takes the host's default, and one above the host's most is held to the most, not refused, so a spec stays placeable on any host. It is refused with `network`, since a network's member is not a Machine. The Machine API's spec takes the same `egressLimits` (spec release 8), each field at most 1,000,000 and kept as asked, and orch and single-host mode pass it to the host's create. A repeat of a create with other limits is 409, as with any field.
6. **Where the limits live.** hostd writes what a create asked for, when it asked for anything, into the microVM's mvmd annotation `mvm-hostd/egress-limits` as JSON. mvmd keeps it unchanged for the microVM's life and carries it to a microVM restored from its snapshot ([ADR 0073](./0073-a-machine-carries-the-annotations-its-client-sets-at-create-and-mvmd-keeps-them-opaque-and-unchanged.md)); hostd reads it when it admits a microVM to `machines`, at start when it adopts them and on each pass of its reconciler. A microVM without it, or with one that does not parse, takes the host's limits. Every Machine in `machines`, an OS-form microVM on no network included, is held; a network's member is not.

## Options considered

- **Shape with `tc` on each tap.** A Machine's sent packets arrive at its tap's ingress, so shaping them needs an IFB device per tap and a second tool beside nftables, outside `inet naru`, which the decision named. A policer in the table holds a TCP flow near the rate, does not stop the Machine, and is generated and tested as the rest of the table is.
- **Count connections and meter rates in the forward chain only.** Most of a Machine's traffic goes to the gateway, which the forward chain never sees; the prerouting chain sees both.
- **Refuse a create above the host's most.** Orch places a Machine on any host whose resources fit, and hosts may set different most values; a refusal at the host would fail a placement orch could not foresee. Holding it to the most keeps the spec placeable, and `GET /v1/host` says what each host allows.
- **Keep the limits in hostd's state file.** The set `machines` is rebuilt from mvmd's microVMs at start, not from the file; a file keyed by address could hand one Machine's limits to another that took its address while hostd was down. The annotation lives and dies with its microVM.
- **One rule per Machine.** It would name each address with its own threshold, but grows the table with every Machine; one rule per distinct value grows with the values in use, which a host's defaults keep few.

## Consequences

- A host that serves other people's Machines runs with `--management-prefix`, and an operator who wants Machines faster or with more connections raises the `-max` flags as well as, or instead of, the defaults (`docs/operations/install.md`).
- The Machine API's spec release 8 adds `egressLimits`; a server of an earlier release refuses it as an unknown field, 400 `invalid` (MA-28), so a caller sends it only to release 8 or later.
- The counters of the three rules are read with `nft list chain inet naru machine_limits`, and replacing the table resets them, as for every rule of the table.
- Holding the rate at 20 Mbit/s within 10%, and the count at 256 on a real host, are checked on the owner's PC, not by the golden files.

## Signs the decision was wrong

- A Machine sends mail, or more than its rate or connections, by a path the chain does not see: a protocol other than TCP to a mail port, IPv6 from a tap, or a gateway that dials from a user other than `mvm-egress`.
- The policer holds TCP well below the rate, or bursts well above it, on a real path, so that a shaper is needed after all.
- Callers ask for limits above most hosts' most often enough that orch has to place by them.

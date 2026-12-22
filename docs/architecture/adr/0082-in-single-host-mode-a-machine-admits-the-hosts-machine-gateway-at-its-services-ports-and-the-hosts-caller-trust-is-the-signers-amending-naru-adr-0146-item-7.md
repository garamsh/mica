# ADR 0082: In single-host mode a Machine admits the host's machine gateway at its services' ports, and the host's caller trust is the signer's, amending naru ADR 0146 item 7

> Status: retired by PR #1250: single-host mode was removed with mica-hostd (garamsh/mica#1148); it was accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #898. It adds to item 7 of [naru ADR 0146](../naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md), whose body is not edited. The decision is sauce's, posted on #898 (comment 7615382511) after the question that #913 left there.

## Context

- **What reaches a Machine under orch.** Orch creates a Machine's microVM with an ingress that admits orch's mesh pool at each service's port and nothing else, and the host's proxy dials the Machine from its host's mesh address ([naru ADR 0112](../naru/adr/0112-a-machine-is-reached-by-a-stable-name-through-naru-proxy-which-terminates-tls-reads-the-routes-orch-pushes-to-its-host-and-forwards-over-the-mesh-amending-adr-0085-items-3-5-and-6.md) item 7, `orch/internal/machines`).
- **A single host has no mesh.** naru ADR 0146 item 7 has hostd write the routes file for its own proxy, but leaves the ingress unsaid, and #913 created each Machine with an empty ingress, which micad reads as admitting no source. The proxy had routes to services it could not reach.
- **Where the proxy dials from.** With no mesh address in the routes file, the proxy lets the kernel choose its source. micad puts its IPv4 gateway on every tap as the host's address there and routes each Machine's address to its tap ([ADR 0011](./0011-each-machine-gets-a-routed-tap-and-addresses-micad-assigns.md)), so the host's own connection to a Machine leaves from the gateway, which hostd knows as `--machine-gateway`.
- **What another Machine arrives from.** micad masquerades only what leaves the node; a packet from one Machine to another is routed between their taps with the sender's own address (`daemon/internal/hostnet`, the postrouting rules). A rule for the gateway therefore admits the host and no Machine, as long as that holds.
- **Caller-only services.** A service with `callerOnly` is routed only with the caller trust the table carries ([naru ADR 0138](../naru/adr/0138-a-service-can-be-caller-only-and-naru-proxy-then-forwards-it-only-for-the-machines-callers-certificate-adding-to-adr-0112.md)), which orch reads from the authorities it verifies callers with and the signer's revocation list. A single host had no one to give it, so #913 left those routes out.

## Decision

**In single-host mode, each Machine's ingress admits the host's machine gateway (`--machine-gateway`) at each of its services' ports, over TCP, and nothing else; traffic from another Machine of the host keeps its own source address; and hostd fills the caller trust of its routing table from the signer on the host, its authorities and its revocation list, as orch fills its own.**

1. **The ingress.** hostd's single-host reconciler creates a Machine's microVM with one ingress rule per service: the gateway as a /32, TCP, the service's port. The ingress is fixed at create, as under orch.
2. **The condition.** A Machine's traffic to another Machine of the same host must reach it with the sender's own address, never translated to the gateway, or rule 1 would admit every neighbour. This is micad's behaviour now, and a test of micad's network shows it with the real kernel's routing and nftables in a network namespace of its own; a change that translates traffic between taps breaks it. No end-to-end test holds it: a connection between two Machines is forwarded by the host, and a CI runner's own firewall can drop forwarded traffic before micad's rules decide, so a real host checks it by hand.
3. **A proxy needs a gateway.** hostd refuses to start in single-host mode with a proxy and no `--machine-gateway`, since its Machines would admit nothing the proxy sends.
4. **Caller trust.** With each table it writes, hostd in single-host mode puts the authorities that issue its callers' certificates and the revoked serials and callers of the signer's list, which its Machine API already checks callers against (naru ADR 0146 item 5). Caller-only services then get routes on a single host under naru ADR 0138's rules, and a table without the trust leaves them out as before.

## Options considered

- **A setting of its own, `--machine-ingress-prefix`.** hostd would admit a configured prefix. Nothing needs another source now; it can be added when something does.
- **Require a management prefix and admit the mesh, as orch does.** One path for both modes, but it forces a virtual network and its WireGuard state on a one-server mode for a single proxy.
- **The gateway (taken).** No new setting: it is the source the proxy already dials from, and the outbound gateway of #920 sits on the same address, so the way in and the way out of a single host's Machines meet at one address.

## Consequences

- A Machine created by a single host before this change keeps its empty ingress until it is deleted and created again.
- The gateway is a source no Machine can send from only while micad routes traffic between taps untranslated; that is now a property tests hold, not an accident of the masquerade rule.
- A single host's caller-only services become reachable through its proxy for their callers, and their revocations follow the signer's list.

## Signs the decision was wrong

- A process on the host other than the proxy reaches services it should not, because every connection the host makes to a Machine leaves from the gateway.
- A single host is given a mesh or a second address the proxy dials from, and its Machines' services stop answering through it.
- A user needs a Machine's service reached from another Machine of the same host, which this ingress refuses.

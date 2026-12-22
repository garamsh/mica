# ADR 0112: Orch places a Machine only on a host that runs an egress gateway, and a Machine bound to a host that lost its gateway waits, amending naru ADR 0110 item 4

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #1024.

## Context

- **Every Machine leaves through its host's gateway.** Orch creates each Machine as an image-form microVM on no network, whose outbound requests go through the host's egress gateway ([ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md)). `mvm-hostd` started without `--machine-gateway` runs no gateway and answers such a create 501 (`host/internal/api/gateway.go`, `noEgress`).
- **Orch did not read it.** The host's `GET /v1/host` reports the gateway as `egress`, and orch reads it as `Host.Gateway`, but only to give a host its secrets. Placement ([naru ADR 0110](../naru/adr/0110-orch-places-a-machine-on-the-host-that-fits-its-shape-by-capacity-orch-accounts-for-itself-and-labels-and-spreads-machines-across-hosts-amending-adr-0042s-placement.md) item 4) filtered by admission, answer, draining, region, labels, GPUs and room, so a Machine was bound to a host with no gateway. A 5xx is not a refusal, so the create failed again on every pass, and only the pass's error log said why (#1024).
- A Machine that binds a secret already waited `pending` on such a host, with the reason that the host cannot be given the secrets (#1022). One that binds nothing did not.

## Decision

1. **A host that runs no egress gateway is no candidate.** Item 4 of naru ADR 0110 gains a condition, checked after "admitted, answering and not draining" and before the region: the host runs an egress gateway. A Machine no answering, undrained host takes for that reason waits `pending` under item 6, with the reason "no host runs an egress gateway", and the operator's reason names the hosts that run none. A move's target and a restore's host are chosen by the same filters.
2. **A Machine already bound to such a host waits there.** A host can lose its gateway after a Machine was placed on it, as when it is restarted without the flag. Orch asks such a host for no create: the Machine waits `pending`, the caller's reason saying that its host runs no egress gateway and the operator's naming the host, until the host runs one again. A move whose target lost its gateway waits to create the Machine there the same way. A Machine that binds a secret keeps #1022's reason.

## Options considered

- **Only make the Machine wait where it was placed.** It ends the repeated create, but leaves the Machine and its share of the host's allocation on a host that cannot run it while another host with room and a gateway could.
- **Take a 501 as a refusal.** The Machine would be `failed` until its next generation, though nothing is wrong with its spec, and the host would still be asked once per generation.
- **Recreate the Machine elsewhere when its host lost the gateway.** A bound Machine is rebound only on its old host's acknowledgement or abandonment (naru ADR 0109); an operator moves it.

## Consequences

- A cluster whose hosts all run without `--machine-gateway` places no Machine. `mvmctl machine list` shows the reason with the hosts.
- The fake hosts of orch's tests run a gateway unless a test says otherwise, and answer a create 501 when they run none, as `mvm-hostd` does.

## Signs the decision was wrong

- Orch creates a kind of Machine that does not leave through the gateway (a Machine on a network, or the OS form), so a host without one could run it, and this filter keeps it off such hosts.
- Hosts lose their gateway often enough that operators move the Machines left waiting by hand.

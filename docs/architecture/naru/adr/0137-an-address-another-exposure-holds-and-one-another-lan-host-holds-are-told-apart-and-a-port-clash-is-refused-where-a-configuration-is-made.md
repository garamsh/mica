# ADR 0137: an address another exposure holds and one another LAN host holds are told apart, and a port clash is refused where a configuration is made

> Status: retired by PR #1250: exposures were removed with orch and mica-hostd (garamsh/mica#1148); it was accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#509.

## Context

- The Machine API defaults to port 7600, which a signer's `spec.signer.peerListen` may also take.
- A stored configuration and the user-data are parsed again at every boot.
- orch refuses an apply for a held address with 409. A host refuses a lease whose address its ARP probe finds held with 409, which reaches only orch's log: the apply has already answered.

## Decision

1. With `spec.orch.machineZone` set, `naructl gen node` and an apply refuse a configuration whose Machine API and signer peer listener take one port on one address, or on one port when either is unspecified. Parsing a configuration does not.
2. orch's 409 for a requested address another exposure holds carries `code` `address-held`.
3. A host's 409 for an address its ARP probe finds held carries `code` `address-taken`. orch then keeps the exposure `pending` with `refusal` `address-taken`, cleared when a host takes the lease or the exposure moves.

## Options considered

- **Refuse the overlap when a configuration is parsed.** Rejected: a Node that already holds one would not boot.
- **Change a default port.** Rejected: the Machine API's callers and the peers' configurations name the ports they have.
- **Refuse the apply for an address another LAN host holds.** Rejected: only the host that leases it probes, after the apply answers.

## Consequences

- A Node that already has the overlap is refused every apply until the patch names another `spec.orch.machineApiListen`.
- A host of an earlier release sends no code, so its refusal shows only in orch's log.

## Signs the decision was wrong

- Another pair of listeners of one Node collides: then every listener should be checked at once.

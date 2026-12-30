# ADR 0254: A DPoP proof names a host the node agent is served as, and after a start none is taken that an earlier run may have taken, amending ADR 0252 items 3 and 4

> Status: accepted
> Date: 2026-12-30

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0252](./0252-the-node-api-takes-a-token-bound-to-a-key-only-with-a-dpop-proof-for-the-call-each-proof-once-amending-adr-0125-item-3-and-adr-0232-item-12.md) item 4 compares the host in a proof's URL with the one the call names. RFC 9449 section 4.3 has a server compare it with its own.
- Its item 3 takes a proof whose time is up to a minute ahead of the node agent's clock, and has a node agent refuse the proofs made before it started. Which proofs an earlier run may have taken follows from how far ahead a proof's time may be, not from the start alone.

## Decision

The rules are in [computer.md](../computer.md), CC-5, and [workspace.md](../workspace.md); this records what was chosen.

1. **The host a call with a bound token names is one the node agent is served as**: a name or an address that its serving certificate is for, or the host of the endpoint it writes on its Sandboxes. The proof's URL names the same host, as before. A token without `cnf` is taken at any host.
2. **A proof's time is at most 5 seconds ahead of the node agent's clock**, and at most a minute behind it, as before.
3. **A node agent that starts refuses each proof that an earlier run may have taken**: those whose time is no later than 5 seconds after its start.

## What this amends

- ADR 0252 item 3: how far ahead a proof's time may be, and which proofs are refused after a start.
- ADR 0252 item 4: the host is one the node agent is served as, and not any that the call names.

## Consequences

- For the first 5 seconds after a node agent starts, nearly every bound token is refused with status 401, and so is a caller's whose clock is behind for that much longer. A caller tries again with a new proof.
- A caller whose clock is more than 5 seconds ahead is refused.
- A caller that reaches the node by a name that is neither in the certificate nor the endpoint's is refused with a bound token. It fails to verify the certificate as well.
- ADR 0252's third option not taken, the node's own names in place of the call's, is taken in this form: the certificate and the endpoint say which names those are.

## Signs the decision was wrong

- Callers with bound tokens reach nodes through a program that ends TLS with a certificate of its own, under names that the node agent cannot know.
- Callers whose clocks are right to more than 5 seconds are common.

## Options considered

- **A list of hosts in the configuration.** The operator would keep a third place in step with the certificate and the endpoint, and one left out refuses callers.
- **Keeping the proofs taken in a file**, so that a start refuses none that is new. Each call would wait for the disk, for 5 seconds after a start that callers get over by trying again.

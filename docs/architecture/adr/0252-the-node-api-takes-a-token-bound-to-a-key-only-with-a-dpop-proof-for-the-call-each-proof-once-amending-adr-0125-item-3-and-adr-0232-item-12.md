# ADR 0252: The node API takes a token bound to a key only with a DPoP proof for the call, each proof once, amending ADR 0125 item 3 and ADR 0232 item 12

> Status: accepted; items 3 and 4 amended by [ADR 0254](./0254-a-dpop-proof-names-a-host-the-node-agent-is-served-as-and-after-a-start-none-is-taken-that-an-earlier-run-may-have-taken-amending-adr-0252-items-3-and-4.md)
> Date: 2026-12-30

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0232](./0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md) item 12 has a client of the Computer contract prove a bound token by DPoP (RFC 9449) when it opens a session, describes a computer or renews. The base calls of a computer are the node API's, whose rule for a token is [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 3, and that one says nothing of the claim `cnf`.
- An issuer that binds a token to a key says that whoever has the token alone may not use it. A server that takes the token for one call and not for another does not keep that.

## Decision

The rules are in [computer.md](../computer.md), CC-5, and [workspace.md](../workspace.md); this records what was chosen.

1. **A token with `cnf.jkt` needs a proof at every call of the node API**, in the header `DPoP`, for the call's method and its URL. It is served by one check, before the caller is known, so no call can leave it out. The token comes by the scheme `DPoP` of the header `Authorization`, as RFC 9449 section 7.1 has it: a bound token is refused as `Bearer`, and a token without `cnf` by the scheme `DPoP`.
2. **A token with any other `cnf` is refused**, one with another member beside `jkt` too: what is not checked is not taken as checked.
3. **A proof is taken once.** The node agent remembers each until it is too old to be taken, a minute from its `iat`, and refuses one made before the agent started, since it does not know whether that one was used. It remembers at most 4096 for a key.
4. **A proof is signed with ES256**, and the host in its URL is the one the call names.
5. **A token without `cnf` is taken as before.**

## What this amends

- ADR 0125 item 3: a token is checked for its `cnf` too, from every issuer.
- ADR 0232 item 12: the proof is asked for at the base calls as well.

## Consequences

- An unauthenticated call is answered with a challenge for each of the two schemes.
- A caller that sent a bound token with no proof is refused, where the claim was not read before. No client in this repository does.
- After the node agent starts, a caller whose clock is behind is refused until that clock has reached the start.
- A program between a caller and the node that changes the host has to be named in the proof's URL by the host the node sees.

## Signs the decision was wrong

- An issuer in use puts a `cnf` in tokens its callers cannot prove.
- Callers with keys other than P-256 are refused.

## Options considered

- **A proof at `describe` and the session alone**, as ADR 0232 has it. The same token would open a terminal without one.
- **Ignoring a `cnf` that is not `jkt`.** The caller would think the token held to what it is not held to.
- **A nonce from the server for every call** (RFC 9449 section 8). It costs each caller a second request; a renewal has one, on a connection that is open.
- **The node's own address in place of the host the call names.** The path names the Sandbox, which one node runs, so a proof is of no use at another node, and callers reach a node by more names than it knows.

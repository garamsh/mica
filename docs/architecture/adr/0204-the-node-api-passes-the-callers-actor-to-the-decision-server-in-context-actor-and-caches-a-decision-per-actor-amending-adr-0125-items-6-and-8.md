# ADR 0204: The node API passes the caller's actor to the decision server in `context.actor` and caches a decision per actor, amending ADR 0125 items 6 and 8 and ADR 0203 item 4

> Status: accepted
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0203](0203-the-node-api-reads-the-outermost-act-of-a-callers-token-as-its-actor-and-logs-the-caller-and-actor-of-every-allowed-call-amending-adr-0125-item-2.md) gives a caller an actor and decides nothing by it. The bot identity standard (garamsh/mica#1335, level 2) has a decision server decide for the actor and not for its owner alone. AuthZEN 1.0 has no member for an actor, so the standard puts it in `context.actor`. The sandbox-capabilities specification states that member from `specs/sandbox-capabilities/v1.0.0-rc.5` (garamsh/garam#3238 and #3250), the tag MICA pins from here on in place of rc.2 ([ADR 0194](0194-mica-implements-sandbox-capabilities-v1.md) erratum).

## Decision

1. **The request carries the actor in `context.actor`.** When the caller has an actor ([ADR 0203](0203-the-node-api-reads-the-outermost-act-of-a-callers-token-as-its-actor-and-logs-the-caller-and-actor-of-every-allowed-call-amending-adr-0125-item-2.md)), the Access Evaluation request's `context` gains `actor`, the AuthZEN entity `{"type": "bot", "id": <sub>, "properties": {"iss": <iss>}}` of the actor's subject and issuer, opaque to micad, with `properties` left out when the outermost `act` carries no `iss`. A caller without an actor gives a request without `context.actor`. The subject is the caller either way.
2. **A decision is cached per actor.** The cache key of item 8 holds the actor's `iss` and `sub` too, so a decision for one bot is never answered to another bot of the same owner, nor to the owner without one.
3. **The built-in rule is unchanged.** The SubjectAccessReview of item 7 does not carry the actor, and RBAC decides as before: a bot of an owner is allowed what the owner is allowed by the operator's Roles. The cache key's actor splits its entries and changes no answer.

## What this amends

- ADR 0125 item 6's table row for `context` (`time`, `request_id`, `remote_address`, `node`) gains `actor` when there is one; item 8's cache key gains the actor.
- ADR 0203 item 4's "the decision cache's key does not hold it".

## Consequences

- A decision server can allow an owner's bot less or more than the owner.
- A caller acting through several bots is decided once for each, so a decision server is asked more often than before for such a caller.

## Signs the decision was wrong

- The specification's `context.actor` takes another shape than the entity above, and decision servers read it wrongly until the node API follows.
- Operators on RBAC see more decision-cache misses with no change of answer.

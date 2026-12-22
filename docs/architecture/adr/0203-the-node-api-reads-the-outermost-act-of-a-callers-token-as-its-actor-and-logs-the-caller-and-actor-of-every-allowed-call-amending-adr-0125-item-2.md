# ADR 0203: The node API reads the outermost `act` of a caller's token as its actor and logs the caller and actor of every allowed call, amending ADR 0125 item 2

> Status: accepted; item 4 amended by [ADR 0204](./0204-the-node-api-passes-the-callers-actor-to-the-decision-server-in-context-actor-and-caches-a-decision-per-actor-amending-adr-0125-items-6-and-8.md)
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

sauce decided on 2026-12-21 (garamsh/mica#1334) on a standard for tokens that carry a delegation: `sub` is the party that granted the right and `act`, RFC 8693 section 4.1, is the party acting for it. A system that records who acted is at level 1 of the standard. The node API maps only top-level claims to a caller ([ADR 0125](0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) items 2 and 3), so it cannot read `act`, and it logs a call it refuses but not one it allows, so the record of what a caller did lives nowhere on the node.

`act` is an RFC name and `iss` and `sub` inside it, `iss` optional in RFC 8693, are opaque strings to micad: the node API knows nothing of who issues them or what they name.

## Decision

1. **A caller has an actor.** Besides item 2's name, source, issuer, groups and attributes, a caller has an actor: the `sub`, and the `iss` when it has one, of the outermost `act` claim of the verified token it came from, or none.
2. **Only the outermost `act` is read.** A nested `act` inside it, the earlier actors of RFC 8693 section 4.1, is information and is ignored. A token without `act` has no actor and is accepted as before.
3. **A malformed `act` refuses the token.** `act` that is not a JSON object, or whose `sub` is missing, not a string or empty, or whose `iss`, when present, is not a non-empty string, or whose `sub` or `iss` is longer than 1024 bytes (a bound on what the log and the decision cache hold; a long value refuses the token and is not truncated), is refused as an unverifiable token (`unauthenticated`), rather than read as no actor, so a token never passes for one with no actor by carrying a claim the node API could not read.
4. **The actor changes no decision.** Authorization reads the caller as before, ignoring the actor: neither the AuthZEN request nor the SubjectAccessReview carries it, and the decision cache's key does not hold it.
5. **Each allowed call is logged.** The node agent writes one line when a call is authorized, with the request id, the caller's name, the actor's `iss` and `sub` (empty when none or absent) and the action. The line a refused call writes (`forbidden`) and the line of a failed authorization gain the actor. No line holds a token or the value of any other claim.
6. **The mutual TLS sources give no actor.** A certificate has no `act`.

## What this amends

- ADR 0125 item 2's "Every credential ends as one caller": the caller gains the actor above. Item 3 reads one more claim of a verified token, for every OIDC issuer and for the cluster's own service account issuer.

## Consequences

- The node's log says on whose behalf a call was made, for a caller whose token carries a delegation.
- A token an issuer signs with a malformed `act` stops being accepted, where before the claim was never read.
- The node agent logs a line for every allowed call, as many as there are calls.

## Signs the decision was wrong

- An issuer in use puts an `act` of another shape in its tokens, such as a `sub` that is not a string, and its callers are refused.
- The log lines of allowed calls cost more than they are read for.

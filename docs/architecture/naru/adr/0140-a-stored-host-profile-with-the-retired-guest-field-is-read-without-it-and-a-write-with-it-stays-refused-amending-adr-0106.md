# ADR 0140: a stored host profile with the retired guest field is read without it, and a write with it stays refused, amending ADR 0106 in part

> Status: accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#508. It amends [ADR 0106](./0106-micads-guest-digests-are-rendered-at-each-write-from-the-booted-images-guest-json-so-an-upgrade-that-changes-the-guest-manifest-needs-no-new-configuration-amending-adrs-0010-and-0059.md) in part: the consequence that a stored fleet profile with a `guest:` key is refused and orch admits no host until a new one is put.

## Context

- ADR 0106 removed the profile's `guest` field and left a profile orch already stored to the strict reader.
- Such a profile answered `GET /v1/profile` with 500 (#508), and no host could be admitted from it.
- [ADR 0133](./0133-the-person-made-client-authorities-are-refused-where-naru-does-not-write-them-and-a-joined-hosts-derived-client-ca-stays-superseding-adr-0125-in-part.md) reads a stored profile that holds the retired `apiClientCA` with the field ignored, and refuses the field where a profile is written.

## Decision

The lead, 2026-12-06:

1. **A stored profile is read without `guest`,** by every reader, the admission of a joined host included. Nothing used the value: the manifest is the booted image's (ADR 0106 item 3).
2. **A write with `guest` stays refused.** ADR 0106 is otherwise unchanged.
3. **A stored profile that does not parse for another reason is 409,** naming `naructl host profile set`.

## Rejected alternatives

- **Refuse the stored profile with a 4xx that names the fix.** The operator would have to write the profile again, registry password included, to remove a value nothing reads.

## Consequences

A fleet that stored its profile before ADR 0106 reads it and admits hosts with no step of the operator's. The stored bytes keep `guest` until the profile is set again.

## Signs the decision was wrong

- A retired field's stored value turns out to carry meaning an admission needed.

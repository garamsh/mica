# ADR 0230: The target of contracts and computers is MICA v0.5.0, amending ADR 0224

> Status: accepted
> Date: 2026-12-26

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0224](./0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md) calls the target of [target.md](../target.md) MICA v0.4.0. On 2026-12-26 the owner gave the number v0.4.0 to work that comes before it, and the target became v0.5.0. The design, its steps and their order do not change.

Alternative: **leave the documents at v0.4.0** — rejected. A reader would take the release of that number to hold the target.

## Decision

The target is MICA v0.5.0. Where ADR 0224, or an ADR it speaks for, says MICA v0.4.0 of the target, it means v0.5.0, and the stages it gives are unchanged: a contract at `v1alpha1` becomes `v1beta1` in MICA v0.5.0.

## Consequences

The responsibility documents, `README.md` among them, say v0.5.0. Merged ADRs keep their words.

## Signs the decision was wrong

The number is moved again, so that naming the target by a release number is what misleads.

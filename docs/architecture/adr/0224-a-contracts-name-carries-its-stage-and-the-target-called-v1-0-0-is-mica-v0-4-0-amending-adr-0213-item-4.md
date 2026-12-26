# ADR 0224: A contract's name carries its stage, and the target called v1.0.0 is MICA v0.4.0, amending ADR 0213 item 4

> Status: accepted; the target it calls MICA v0.4.0 is MICA v0.5.0 ([ADR 0230](./0230-the-target-of-contracts-and-computers-is-mica-v0-5-0-amending-adr-0224.md))
> Date: 2026-12-23

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The design accepted on 2026-12-22 ([target.md](../target.md)) called its target MICA v1.0.0. On 2026-12-23 the owner renamed it: it is MICA v0.4.0, and Adam v1.0.0 is Adam v0.1.0. 1.0.0 comes later, once our own service has run on these releases for some time and the contracts have settled. The design, its steps and their order do not change.
- A release numbered 0.x promises no stable contract by its number, so what a caller may rely on has to be said. Callers already rely on some contracts: garam's connector uses `node-api/v1`, `suspend-memory/v1`, `claim-volume/v1` and others of the capability specification.
- The design named the new session `session/v1` ([ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) item 4), a stable name for something not built.

## Decision

1. **"v1.0.0" in ADRs 0213 to 0219, dated 2026-12-22, means MICA v0.4.0**, and in Adam's ADRs 0001 to 0013 it means Adam v0.1.0.
2. **Names carry the stage.** A new contract, capability or kind begins as `v1alpha1`, becomes `v1beta1` in the target release and `v1` in 1.0.0. The session is `session/v1alpha1` while it is built and `session/v1beta1` in MICA v0.4.0. The same holds for the packages of the Driver, Computer, Body and Plugin contracts and for the common kinds. This amends ADR 0213 item 4's name.
3. **Alpha** may change or go in any release, with no overlap. Both sides pin the exact release. A kind without two devices that differ in nature stays an alpha, in the target release too.
4. **Beta, from the target release through 0.x**: what would break a caller gets a new name (`v1beta2`), and the old name works beside it for one minor release. The release notes name each such change and what a caller does.
5. **Within one beta or `v1` name** only what the compatibility rules call compatible changes.
6. **1.0.0**: contracts proven in use become `v1`, and their last beta names work beside them for two minor releases. From then on a new version stands beside the old for two minor releases. A contract not yet proven stays a beta and says so.
7. **What is `v1` today keeps its name and its promise**: the capabilities garam's connector uses now and the others of the capability specification. The objects of `sandbox.garam.sh` keep their names and their promise too. `display/v1` still ends as the design says, after garam's screen page has moved.
8. **An upgrade in 0.x is from the minor release before**, as [cluster-upgrade.md](../../operations/cluster-upgrade.md) says, and files in volumes are kept. That the memory of a suspended computer outlives an upgrade is not promised; it is [#1364](https://github.com/garamsh/mica/issues/1364).
9. **The second implementation of the Driver contract stays in MICA v0.4.0**, since step 8 is part of the target. The rule of [interfaces.md](../../convention/interfaces.md), "The first stable version (v1 under semver) needs two production implementations that pass the conformance test", belongs to 1.0.0.

## Consequences

- A caller reads a contract's stage from its name.
- Until 1.0.0, a caller of a beta has one minor release to move off a name that is replaced.
- The design's promise of two minor releases of overlap starts at 1.0.0.

## Signs the decision was wrong

- Callers stay on an alpha name because the beta comes too late for them, and each release breaks them.
- One minor release of overlap is too short for a caller to move off a beta name.
- 1.0.0 does not come because no contract is ever called proven.

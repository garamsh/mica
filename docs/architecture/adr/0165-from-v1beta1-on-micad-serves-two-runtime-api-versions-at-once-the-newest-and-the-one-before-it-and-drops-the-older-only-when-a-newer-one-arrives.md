# ADR 0165: From v1beta1 on, micad serves two runtime API versions at once, the newest and the one before it, and drops the older only when a newer one arrives

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0035](./0035-the-runtime-api-streams-listings-and-searches-and-serves-one-alpha-version-at-a-time.md) serves one alpha version at a time and left how many versions are served from `v1beta1` on open (RA-6, garamsh/mica#832). [ADR 0156](./0156-the-runtime-api-numbers-its-requirements-has-releases-within-a-version-reported-by-runtime-info-and-retires-a-deprecated-element-only-in-a-new-version.md) retires a deprecated element only in a new version. On a node the daemon and its clients (the node agent, mica-hostd, mica) are separate programs, packaged apart and upgraded in either order, so a new version that the daemon serves alone refuses every client not yet upgraded.

Alternatives:

- **Keep serving one version at a time** — rejected for beta and later: an upgrade then stops every client until it is upgraded too.
- **Serve every version ever released** — rejected. Each version served is a contract the daemon implements and the conformance test runs, without end.
- **Serve the newest and the one before it** — chosen. One version of overlap is what an upgrade in either order needs.

## Decision

1. **From `v1beta1` on, micad serves two versions at once: the newest and the one before it** (RA-167). The release that first serves `v1beta1` also serves `v1alpha2`, so that step has the same overlap. A version stops being served only in the MICA release that first serves a version newer than the one after it.
2. **Both versions serve one node.** What a call through one makes, a call through the other reads; a version names each element in its own terms. The change that introduces a version states how the older version reports what only the newer one can set.
3. **Runtime info lists both** in `api_versions`, newest first, and each version's runtime info reports its own `release`.
4. **The clients of this repository move to a new version in the MICA release after the one that first serves it**, so a daemon and a client one MICA release apart, in either order, share a version.
5. **Each version served has its own conformance test package**, and the daemon and `runtimeapifake` pass both while both are served (RA-8).

## Consequences

- An upgrade of the daemon or of a client one release at a time never refuses a call; a skip of two releases may.
- The daemon carries two generated services and the translation between their messages while a newer version is current.
- Alpha versions stay one at a time (ADR 0035); this decision starts with `v1beta1`.

## Signs the decision was wrong

- Nodes are upgraded across two releases at once often enough that callers are refused.
- The translation between two versions grows large enough that the older version's behaviour drifts from its conformance test.

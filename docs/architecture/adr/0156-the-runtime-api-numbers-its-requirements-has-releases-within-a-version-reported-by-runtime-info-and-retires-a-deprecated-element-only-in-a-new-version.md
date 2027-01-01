# ADR 0156: The runtime API numbers its requirements, has releases within a version reported by runtime info, and retires a deprecated element only in a new version

> Status: proposed; item 4 amended for one element by [ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#842. It applies to the runtime API the rules `docs/convention/interfaces.md` states for a boundary between separately built components, as [naru ADR 0134](../naru/adr/0134-the-machine-api-has-numbered-spec-releases-a-server-answers-with-its-capabilities-and-an-openapi-description-checked-against-the-go-types-amending-adr-0108-item-2.md) applied them to the Machine API.

## Context

- The runtime API is now the contract between micad and a node agent built and released apart from it (#1085), and micad is to be usable without garam, embedded by another client. `interfaces.md` asks of such a boundary a conformance test that passes or fails an implementation through the interface alone, more than one implementation, and compatibility rules that say how a deprecated element is retired and how a caller learns which elements a peer supports.
- [runtime-api.md](../runtime-api.md) had a version and a rule for changing it, but no conformance test outside the daemon's own tests, no rule for deprecation, and no way for a caller to tell which additions within `v1alpha2` a node holds: a node built before an optional field existed ignores it, and a caller cannot tell that from a node that applied it.
- The owner's decision on #842 (2026-11-29): until a real second runtime exists, the implementations are the daemon, an in-memory fake and a second Driver, and the conformance test runs against all three.

## Decision

1. Each requirement of runtime-api.md carries a number, `RA-<n>`, never reused or renumbered; `lib/runtimeapi/conformance.md` maps each to the scenario of the conformance test that checks it and names what none does.
2. The conformance test is the package `lib/runtimeapi/v1alpha2/runtimeapitest`, which an implementation outside this repository imports and runs over a gRPC connection to itself. It reaches into no implementation. The in-memory implementation is `lib/runtimeapi/v1alpha2/runtimeapifake`. The test runs against the fake, against the daemon in process over its memory Driver, and against the built daemon in `e2e/` over Firecracker and over Cloud Hypervisor.
3. Each addition that keeps the version is the next release of the version, numbered from 1, release 1 being `v1alpha2` as runtime-api.md states it when this decision is merged. `GetRuntimeInfoResponse.release` reports the release a node serves, and `v1alpha2.Release` the release the Go package encodes. A caller uses an element only with a node whose release is at least the one that added it; 0 is a node older than release 1.
4. A release may deprecate an element, marking it in runtime-api.md and in `runtime.proto`. A deprecated element works unchanged while its version is served; only a new version identifier retires it.

## Consequences

- Each addition to the API now raises `v1alpha2.Release`, names its release in runtime-api.md, numbers its requirements and adds them to the conformance map, in the same pull request as the proto change.
- A node agent built against a later release than the node reads `release` before it sends an addition, instead of finding out from a refusal or a silently ignored field.
- The fake serves only the calls the scenarios exercise; the calls that reach a guest or move bytes answer UNIMPLEMENTED until the suite covers them.
- The release is one number: a node cannot claim an addition without every earlier one.

## Signs the decision was wrong

- An implementation needs to offer part of a release, and callers probe calls instead of reading the number.
- The daemon and the fake both pass the suite and a client still fails against one of them on a requirement the map says a scenario checks.

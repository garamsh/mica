# ADR 0134: the Machine API has numbered spec releases a server answers with its capabilities, and an OpenAPI description checked against the Go types, amending ADR 0108 item 2

> Status: retired by PR #1250: the Machine API was removed with orch (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-05

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#476 and #477. It adds to [ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) item 2, whose specification, conformance test, second implementation and version rules stand.

## Context

- Additions keep `machines/v1alpha1`, and a server refuses a request field it does not know, so a caller must learn what a server holds before it sends a field added later. The version alone does not say.
- A caller outside this repository, in Go or not, checks against the specification without reading naru's code.

## Decision

1. The specification has releases within a version, numbered from 1 and raised by one by each addition. `GET .../info` answers the version, the server's release and its capabilities to a caller.
2. A deprecated element is marked in a release, with its replacement, and is retired only by a new version.
3. The specification's requirements are numbered (`MA-<n>`, never reused), and `lib/machineapi/conformance.md` maps each to the conformance scenario that checks it, naming what none does.
4. `lib/machineapi/openapi.yaml` describes the version in OpenAPI 3, carries the spec release, and a test in the module, which `make ci` runs, compares it with the Go types and the client's operations.

## Consequences

- Each addition to the API now changes the release, the OpenAPI file and the conformance map with the types.
- A server of a release before the call answers it 404 `not-found`, so a caller treats that answer as a release older than 1.
- The release is one number: a server cannot claim an addition of a later release without all of the earlier ones.

## Signs the decision was wrong

- An implementation needs to offer part of a release, and callers probe operations instead of reading the number.
- The OpenAPI file and a server disagree in a way the type comparison passes, such as a status code or a required field, and a generated client fails on it.

# ADR 0132: A Machine API file write follows no link and creates the missing directories of its path

> Status: retired by PR #1250: the Machine API was removed with orch (garamsh/mica#1148); it was accepted
> Date: 2026-12-05

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#455 and garamsh/naru#488. It adds to the file calls of [ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) item 6, whose body is not edited.

## Context

- **What a write did.** `PUT .../machines/{name}/files?path=` reaches micad's guest agent through the Machine's host, and the agent acted on what the path named after following every symbolic link: a write replaced the resolved file, so a link stayed a link and its target changed. Code running in the guest can plant a link where a caller is about to write, at the file or at a directory on the way, and so send the write to a file the caller never named (#455).
- **What a write lacked.** A write below a directory that did not exist was 404 `file-not-found`. garam-bot's Machine provider maps its `WriteFile`, whose interface (FILE-4, garam-bot interface 3) creates missing parents and follows no link to make or enter one, onto this call, and writes its tokens below directories the image does not have (#488).
- **Where it can be closed.** Only the component that opens the path can: a check by orch or the host before the write races a guest that swaps a link in between. micad's guest agent therefore implements it (MICA ADR 0074), and naru states the rule, tests it and pins the micad that has it.

## Decision

1. **A write follows no link at any component of its path.** A link at the path itself is replaced, as a rename over it replaces it, and its target is left. A link at a directory of the path, a file where the path needs a directory, and a directory, FIFO, socket or device at the path are 422 `invalid`, and nothing is written. So are a path with a `..` component and `/` itself, which name no file below the root. The status is the one §Codes gives a refused field, which the path is; it is the answer micad's invalid-argument already reaches a caller as.
2. **A write creates each missing directory of its path**, mode 0700 and owned by root, the user micad's guest writes files as, and never through a link: every refusal of item 1 comes before the first directory is made. A write that fails after that leaves the directories it made.
3. **A read follows links**, as before: it sends bytes out and changes nothing in the guest.
4. **Both implementations under the conformance test enforce it.** The scenario `FileWrites` checks, of items 1 and 2: a link at the path, replaced and its target left; an absolute and a relative link at a directory of the path, a dangling link where a directory is missing, a file where the path needs a directory, a directory at the path, a path with `..`, and `/`, each 422, with nothing found afterwards where a write through a link or `..` would have landed and the file in the way left as it was; and a write below three missing directories, read back. It does not check the mode or owner of the directories made, which the Machine API cannot read, nor a FIFO, socket or device at the path, which no call can make. It plants links through `Config.Symlink`, a stand-in for code running in the guest, as `Config.ExpireLog` stands in for time: `machineapifake` and orch's test hosts plant one directly, and a deployment whose guest has `ln` plants one with an exec.

## Consequences

A caller writing into a guest it does not trust gets the file it named or a refusal, never a file elsewhere, and writes a file below directories that do not exist in one call. A caller that wrote through a link to a file on purpose now replaces the link. A failed write can leave empty directories. The API's messages do not change, so the version stays `machines/v1alpha1`; a naru that pins a micad without MICA ADR 0074 does not meet the rule, so the release that carries it says so.

## Signs the decision was wrong

Callers write through links on purpose. An image keeps a directory callers write into behind a link and writes there are refused. Callers ask for directories other than 0700 and root, or for a write that creates none.

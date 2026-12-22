# ADR 0147: A Machine API file read follows no link, superseding ADR 0132 item 3

> Status: retired by PR #1250: the Machine API was removed with orch (garamsh/mica#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#1020. It supersedes item 3 of [ADR 0132](./0132-a-machine-api-file-write-follows-no-link-and-creates-the-missing-directories-of-its-path.md), "A read follows links"; items 1, 2 and 4 stand, and item 4's scenario is extended below.

## Context

ADR 0132 left `GET .../machines/{name}/files?path=` following links, because a read sends bytes out and changes nothing in the guest. garam-bot's interface 3 (release 0.10.0), READ-1, reads a file the caller does not trust the Machine to have left alone: code in the Machine can plant a link where the caller reads, and the caller gets the file the link names in place of the one it asked for. Only the component that opens the path can close that, as for the write (ADR 0132, Context): micad's Guest Agent now opens a read with no link followed (MICA ADR 0103), and this ADR states the rule for the Machine API and tests it.

## Decision

1. **A read follows no link at any component of its path.** A link at the path itself, a dangling one included, a link at a directory of the path, a file where the path needs a directory, and a directory, FIFO, socket or device at the path are 422 `invalid`, and nothing is sent. So are a path with a `..` component and `/` itself, which name no file. The status is the one the write's refusals have and §Codes gives a refused field, which the path is; it is the answer micad's invalid-argument already reaches a caller as. A path that names nothing is 404 `file-not-found`, as before.
2. **Both implementations under the conformance test enforce it.** The scenario `FileReads` checks, of item 1: a link to a file at the path, a link to a directory at the path, an absolute and a relative link at a directory of the path, a dangling link at the path and at a directory of it, a directory at the path, a file where the path needs a directory, a path with `..`, and `/`, each 422, with the file the links name unchanged and read by its own path, and a path that names nothing 404. It does not check a FIFO, socket or device at the path, which no call can make. It plants links through `Config.Symlink`, as `FileWrites` does. `FileWrites` no longer reads through a link to show that its setup took, since that read is refused now.
3. **The read takes no `limit` query parameter.** A caller that bounds what it takes ends its read at the bound, and the response stays at most 16 MiB (413 above). A bound the server holds would need the host API and micad's call to carry it, which is a decision of its own; it waits until a caller asks for it with a case.

## Consequences

A caller reading from a Machine it does not trust gets the file it named or a refusal, never another file. A caller that read through a link on purpose is refused, and reads the link's target by its own path. A read of a path with a `..` component, which resolved before, is 422. The API's messages do not change, so the version stays `machines/v1alpha1`.

## Signs the decision was wrong

Callers read through links on purpose and ask for a way to follow them. An image keeps a directory callers read from behind a link and reads there are refused. Callers ask for a bound the server holds, because the 16 MiB they receive before they can cut is too much.

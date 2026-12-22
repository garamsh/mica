# ADR 0103: The Guest Agent's read follows no link, amending ADR 0074

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mvmd#1019. It replaces the last paragraph of [ADR 0074](./0074-the-guest-agents-write-and-patch-follow-no-link-and-a-write-creates-the-missing-directories-of-its-path.md)'s Decision, "A read, a listing and a search still follow links", for the read; the rest of that ADR stands.

## Context

ADR 0074 left a read following links because a read sends bytes out and changes nothing in the guest. That held while no client acted on what it read. garam-bot's interface 3 (release 0.10.0), READ-1, reads a file the caller does not trust the workspace to have left alone, and returns it as the file the caller named: code in the guest can plant a link where the caller reads, at the file or at a directory on the way, and so have a file the caller never named sent in its place. A client cannot rule this out by checking first, since the guest can swap the link in between the check and the read; only the agent, which opens the path, can. garam-bot holds the size bound itself by cancelling the stream at one byte past its limit, so the call needs no limit field.

## Decision

**A read follows no link at any component of its path.** The agent opens the file from the root as a write and a patch open their directory (ADR 0074): one `openat2` with `RESOLVE_NO_SYMLINKS`, `RESOLVE_NO_MAGICLINKS` and `RESOLVE_BENEATH` for the directories, and where that does not open them, a walk with `O_NOFOLLOW` that decides the answer; then the name in that directory with `O_NOFOLLOW`, without waiting for a writer. A link at the file is refused as invalid with a `WrongFileKind` detail naming a regular file, and a link or a non-directory at any other component with one naming that component and a directory. Nothing is sent. A dangling link is a link, so it is refused the same way and not found. What is no regular file stays refused, as before.

**A path with a `..` component, or naming only the root, is invalid.** The daemon refuses it before the Guest is called, as it does for a write and a patch, since the agent's refusal carries no detail and would reach the client as failed.

**A listing and a search still follow links**, and so does the placement of `RunConfig.files` (ADR 0048).

## Consequences

A client reading from a guest it does not trust gets the file it named or a refusal, never another file. A client that read through a link on purpose is refused; naru, the only client, did not rely on it, and a client that wants the target reads the target's path. A read of a path with a `..` component, which resolved before, is invalid. The runtime API's messages do not change, so the version stays `v1alpha2`.

## Signs the decision was wrong

Clients read through links on purpose and ask for a flag to follow them. An image keeps a directory a client reads from behind a link (`/var/run`, a home directory moved to another disk) and reads there are refused in practice. Clients ask for the same of a listing and a search.

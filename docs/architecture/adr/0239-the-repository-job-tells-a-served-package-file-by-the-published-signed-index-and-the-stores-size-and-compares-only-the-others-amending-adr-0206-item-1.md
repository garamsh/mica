# ADR 0239: The repository job tells a served package file by the published signed index and the store's size, and compares only the others, amending ADR 0206 item 1

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0206](./0206-the-repository-job-skips-a-package-file-only-when-the-store-serves-the-same-bytes-amending-adr-0116-item-4.md) reads each package file from the public address and compares it, since a file signed again with another key keeps its size. In the run of `v0.4.0` comparing took as long as reading the releases, and the job reached its limit ([run 52024173190](https://github.com/garamsh/mica/actions/runs/52024173190), garamsh/mica#1454).

The published index names each package file with its SHA-256, under a signature, and it was put after the files it names.

Candidates weighed:

- **The size alone.** ADR 0206 records the failure.
- **The store's `ETag` or checksum headers.** What they hold depends on how a file was uploaded and on the store.
- **The signed index and the size** — chosen.

## Decision

1. **A package file is skipped, without being read, when the published index signed by the current key lists its SHA-256 and the public address answers its size.**
2. **Any other package file is skipped only when the public address serves the same bytes,** and put otherwise, as ADR 0206 item 1 has it for every file.

## What this amends

- ADR 0206 item 1: reading every package file from the public address.

## Consequences

- A run reads from the public address only the package files the published index does not list as built, such as those of a release added since.
- After the signing key changes, the published index does not verify with the new key, so the next run compares every package file. An rpm of an earlier release that another key signed is signed again on every run, with a new time, so every run from then on reads it and puts it again, at an address served as immutable.
- A run that stops after putting a package file over and before putting its index leaves an index that lists the old bytes. If the next run builds those old bytes again and the size is the same, the file stays as the stopped run put it. It takes a signing key changed and changed back to meet this.

## Signs the decision was wrong

- `dnf` or `apt` reports a checksum mismatch for a package file a run skipped by the index.

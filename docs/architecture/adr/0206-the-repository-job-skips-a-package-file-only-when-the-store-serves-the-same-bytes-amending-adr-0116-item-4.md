# ADR 0206: The repository job skips a package file only when the store serves the same bytes, amending ADR 0116 item 4

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0116](./0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md) item 4 skips a package file that the public address serves at the same size. Item 3 signs every `.rpm` again. `rpmsign --addsign` leaves a file alone when it already carries the signature of the same key, so while one key signs every release the bytes do not change. When the key that signs is not the one that signed the release, such as after a new signing subkey, each run writes a new signature into a file of the same size.

The job was rehearsed on 2026-12-22 against a local S3 store holding the packages of `v0.1.0-dev.22`, with a key other than theirs. The second run skipped every `.rpm` by size and put `repodata/` listing the digests of the newly signed files, and `dnf install micad` in a Fedora container failed with `checksum doesn't match`.

## Decision

1. **A package file is skipped only when the public address serves the same bytes.** The job reads each file from the public address and compares it; a file that differs or cannot be read is put.

## What this amends

- ADR 0116 item 4: "skipped when the public address serves it at the same size".

## Consequences

- A run reads every served package file from the public address, besides the reading of ADR 0116 item 2.
- After the signing key changes, every run puts the `.rpm` files of the earlier releases again, since each run's signature differs. From such a put until `repomd.xml` is put and the cache is purged, `dnf` can read a file that the metadata it holds does not list.

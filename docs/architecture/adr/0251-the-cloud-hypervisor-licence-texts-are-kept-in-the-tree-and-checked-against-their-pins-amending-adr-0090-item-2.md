# ADR 0251: The Cloud Hypervisor licence texts are kept in the tree and checked against their pins, amending ADR 0090 item 2

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0090](./0090-each-vmm-ships-as-a-mica-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-micads-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md) item 2 has `tooling/cloud-hypervisor/fetch.sh` download the two licence texts from the release's tag at `raw.githubusercontent.com`, because the release publishes the binary alone.
- The release's binary is kept between CI runs; the texts were asked of a second host by every run that had no copy of them. A run of `dev` failed when that host answered 503 for one of them eight times, and no test of that job reads the text.
- The two texts are small, and their digests are pinned beside the binary's.

## Decision

1. **`tooling/cloud-hypervisor/LICENSES/` holds the two texts**, byte for byte as they are at the pinned tag.
2. **`fetch.sh` downloads neither.** It checks each file against its pin before it copies it beside the binary, so a changed file or a changed pin fails the run.
3. **A version that changes a text** replaces the file and the pin in the same pull request, from the tag's tree.

## Options considered

- **Keeping the downloads in a CI cache.** A run with no cache still asks the host, and so does every build outside CI.
- **A mirror or more retries.** The project publishes no second address for the texts, and the eight attempts already span two minutes.

## Consequences

- Making the Cloud Hypervisor package reaches the release host alone.
- A bump has one more file to look at when the licence of the release changes. The pin does not tell that the file is the tag's: whoever moves the pins reads the tag's texts, as they did to write the digests.

## Signs the decision was wrong

- A release ships a text that differs from its tag's.

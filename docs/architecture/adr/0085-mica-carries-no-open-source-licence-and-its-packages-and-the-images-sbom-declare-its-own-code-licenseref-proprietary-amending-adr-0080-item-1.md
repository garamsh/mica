# ADR 0085: MICA carries no open-source licence, and its packages and the image's SBOM declare its own code `LicenseRef-Proprietary`, amending ADR 0080 item 1

> Status: accepted; item 1 amended by [ADR 0090](./0090-each-vmm-ships-as-a-mica-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-micads-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md), under which the VMM packages declare their upstream licence
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #961. It replaces the licence sentence of item 1 of [ADR 0080](./0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md), whose body is not edited, and settles the licence [naru ADR 0076](../naru/adr/0076-a-tag-publishes-once-and-a-release-is-signed-attested-and-carries-an-sbom-and-the-corresponding-source.md) left to the owner for MICA's pin. The decision is sauce's, on garamsh/discussions#9 (https://github.com/garamsh/discussions/discussions/9): the comment of 2026-12-11T15:15:28Z ("micad 첫 판과 배포 방식", item 2) and the comment of 2026-12-11T15:17:09Z ("저장소 공개").

## Context

- **What the owner decided.** garam and micad carry no open-source licence: no LICENSE file, no licence badge in the README and no open licence in a package's licence field. The repository stays public and all rights are reserved. Where a package format needs a licence value, it says so, "Proprietary" or the like.
- **What the repository declared.** The nfpm descriptions in `packaging/nfpm/` declared `NOASSERTION`, and `mica-guest` `GPL-2.0-only AND NOASSERTION` for the Linux kernel it carries (ADR 0080 item 1). The image's pin of micad (`image/pkgs/mica/pin.env`) stated `MICA_LICENSE=NOASSERTION`, which naru ADR 0076 left for the owner to decide. The repository has no LICENSE file, and the Cargo manifests set `publish = false` and no `license` key.
- **What the formats do with the value.** nfpm v2.48.0 (`tooling/nfpm/go.mod`) writes the value into an `.rpm`'s `License` tag (`rpm/spec.go`) and an Arch package's `.pkginfo` `license` line (`arch/arch.go`), and writes none into a `.deb`'s control file. The SBOM `naru-release` writes is SPDX 2.3 (`tooling/qemu/internal/release/sbom.go`), whose `licenseDeclared` is an SPDX expression; SPDX names a licence that is not on its list with a `LicenseRef-` identifier, which a document defines under `hasExtractedLicensingInfos` (SPDX 2.3, clause 10, "Other licensing information detected").

## Decision

**This repository's own code is declared `LicenseRef-Proprietary`, defined as "All rights reserved. No licence to use, copy, modify or distribute this software is granted."; third-party content keeps its own licence beside it. The repository gets no LICENSE file and no licence badge.**

1. **The packages** (replaces ADR 0080 item 1's licence sentence). Every package's nfpm description declares `license: LicenseRef-Proprietary`, and `mica-guest`'s `GPL-2.0-only AND LicenseRef-Proprietary`: the Linux kernel it carries is GPL-2.0-only, and its initrds hold this repository's programs.
2. **The image's pin of mica.** `image/pkgs/mica/pin.env` states `MICA_LICENSE=LicenseRef-Proprietary`. The SBOM carries, under `hasExtractedLicensingInfos`, the definition of each `LicenseRef-` a pin's licence line names, and `naru-release` fails on a pin that names one it has no definition of.
3. **Nothing else declares a licence.** No LICENSE file, no licence badge and no `license` key in a Cargo manifest; the crates stay `publish = false`.

## Options considered

- **`Proprietary`, the bare word the decision gives as an example.** nfpm writes either value as it is, but `Proprietary` is not an SPDX identifier, so `GPL-2.0-only AND Proprietary` is no valid expression and the SBOM's `licenseDeclared` would not be one. `LicenseRef-Proprietary` keeps the word and is one value for the packages and the SBOM alike.
- **Keep `NOASSERTION`.** It declares no open licence, but it says the licence is not stated, which no longer holds now that the owner has stated it, and SPDX does not allow `NOASSERTION` inside a compound expression such as `mica-guest`'s.
- **A LICENSE file that reserves all rights.** The decision names no LICENSE file, and the definition in the SBOM and the packages' value carry the statement where a tool reads it.

## Consequences

- An `.rpm` and an Arch package of a release show `LicenseRef-Proprietary`; a `.deb` shows no licence, as before.
- A pin under `image/` that names a new `LicenseRef-` needs its definition in `naru-release` (`tooling/qemu/internal/release/sbom.go`), or the release fails.
- `mica-guest`'s expression names the kernel's licence and not that of `mkfs.erofs` in the converter initrd, which ADR 0080 §Consequences records as under the GPL; #962 reads it from erofs-utils's source and adds it.

## Signs the decision was wrong

- A distribution's or a package tool's check refuses `LicenseRef-Proprietary` in a package's licence field, so a release cannot be installed or published there without another value.
- An SPDX validator refuses the SBOM's definition of `LicenseRef-Proprietary`.

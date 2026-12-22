# ADR 0093: mica-guest declares the licences of the mkfs.erofs its converter initrd carries beside the kernel's and its own, amending ADR 0085 item 1

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #962. It amends item 1 of [ADR 0085](./0085-mica-carries-no-open-source-licence-and-its-packages-and-the-images-sbom-declare-its-own-code-licenseref-proprietary-amending-adr-0080-item-1.md), whose body is not edited, as that ADR's §Consequences says #962 would. The rule that third-party content keeps its true licence is sauce's, on garamsh/discussions#9 (https://github.com/garamsh/discussions/discussions/9, comments of 2026-12-11T15:15:28Z item 2 and 15:17:09Z).

## Context

- **What the package carries.** The converter's initrd holds a statically linked `mkfs.erofs` that `converter/mkfs-erofs/build.sh` builds from erofs-utils 1.9.4, the commit `f36cadb5c563995ab3aa8572a60ed6b721b9557d` the tag points to ([ADR 0080](./0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) §Consequences records it as under the GPL).
- **What erofs-utils says of its licence.** Read here from the archive `build.sh` pins, after its SHA-256 matched. Its `COPYING` says most `lib` and `include` files are `GPL-2.0+ OR MIT` and all other files MIT unless stated otherwise. The headers of the files `build.sh`'s configuration compiles into `mkfs.erofs` (`--without-xxhash`, no lz4, lzma, zstd, libdeflate, uuid, curl, openssl or fuse) name: `GPL-2.0+ OR MIT` (every `lib` file but the three below), `MIT` (`mkfs/main.c`), `GPL-2.0` (`lib/hashmap.c`, and the headers `include/erofs/hashmap.h` and `flex-array.h` that it and `lib/blobchunk.c` include), `BSD-2-Clause OR GPL-2.0-only` (`lib/xxhash.c`) and `Unlicense` (`lib/sha256.c`).
- **What the expression named.** `GPL-2.0-only AND LicenseRef-Proprietary`: the kernel's licence and this repository's own.

## Decision

**`mica-guest`'s licence is `GPL-2.0-only AND GPL-2.0-or-later AND MIT AND BSD-2-Clause AND Unlicense AND LicenseRef-Proprietary`, and `converter/mkfs-erofs/build.sh` states `EROFS_LICENSE='GPL-2.0-only AND GPL-2.0-or-later AND MIT AND BSD-2-Clause AND Unlicense'` beside `EROFS_VERSION`.**

1. **The expression** (replaces ADR 0085 item 1's `mica-guest` value). It names every licence the compiled files of erofs-utils state, as the pins under `image/` name theirs: an `OR` of a file's header is written as the licences it offers, since the binary is the work of all its files and the recipient takes each file under any licence it offers. The kernel's `GPL-2.0-only` is the same identifier as `lib/hashmap.c`'s, so it is named once.
2. **The pin.** `EROFS_LICENSE` is the same expression without `LicenseRef-Proprietary`, beside `EROFS_VERSION`, and moves with the pin when a version's headers differ. `tooling/packages` checks the packages against the value `check.go` holds.

## Options considered

- **`GPL-2.0-only AND LicenseRef-Proprietary` unchanged.** It is a valid expression but omits MIT, BSD-2-Clause and Unlicense code that ships in the package, against the rule that third-party content keeps its true licence.
- **Only the dual licence, chosen as MIT.** `lib/hashmap.c` is `GPL-2.0` with no MIT alternative, so the binary cannot be called MIT alone.
- **Name zlib, musl and zig's runtime too.** They are statically linked into `mkfs.erofs` but are not erofs-utils's, and #962 asks for erofs-utils's licence; they are filed as their own issue.

## Consequences

- An `.rpm` and an Arch package of `mica-guest` show the longer expression; a `.deb` shows no licence, as before.
- A change of the erofs-utils pin re-reads the headers of the files it compiles and states the result in `EROFS_LICENSE`.
- `mkfs.erofs` is under the GPL as a whole (ADR 0080 §Consequences) whichever of a file's offered licences a recipient takes.

## Signs the decision was wrong

- A newer erofs-utils compiles a file whose header names a licence this expression lacks, and the pin's change keeps it out.
- An SPDX validator refuses the expression.

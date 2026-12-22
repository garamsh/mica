# ADR 0096: mica-guest also declares zlib's licence for the mkfs.erofs it carries and states that musl and zig's runtime add no other, amending ADR 0093 item 1

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #981. It amends item 1 of [ADR 0093](0093-mica-guest-declares-the-licences-of-the-mkfs-erofs-its-converter-initrd-carries-beside-the-kernels-and-its-own-amending-adr-0085-item-1.md), whose body is not edited, and whose Options considered left zlib, musl and zig's runtime for this issue.

## Context

- **What is linked.** `converter/mkfs-erofs/build.sh` builds `mkfs.erofs` statically with zig 0.17.1 for musl, and links zlib 1.4 (`-lz`). Their sources are the files the script pins, each downloaded here and checked against its SHA-256.
- **zlib.** Its `LICENSE` is the zlib licence ("This software is provided 'as-is' ..."), SPDX `Zlib`. `mkfs.erofs` calls `inflate`, `inflateInit2_`, `gzdopen` and `gzread` from it.
- **musl.** zig's `lib/libc/musl/COPYRIGHT` says musl as a whole is under the standard MIT licence, and lists third-party parts under compatible terms. Of the libc symbols that `liberofs.a` and `mkfs/main.o` leave undefined, the only ones from such a part are the regular-expression set (`regcomp`, `regexec`, `regerror`, `regfree`), TRE, whose files carry the BSD 2-clause text (`BSD-2-Clause`). No libm function, no `crypt` and no ARM code is needed (the package is x86_64).
- **zig's runtime.** zig's `LICENSE` is the MIT licence (Expat) over its compiler runtime.

## Decision

**`mica-guest`'s licence is `GPL-2.0-only AND GPL-2.0-or-later AND MIT AND BSD-2-Clause AND Unlicense AND Zlib AND LicenseRef-Proprietary`, and `build.sh` states `ZLIB_LICENSE=Zlib` and, in a comment, what musl and zig add.**

1. **The expression** (replaces ADR 0093 item 1's value). `Zlib` is added; musl's `MIT` and TRE's `BSD-2-Clause`, and zig's runtime's `MIT`, are the identifiers ADR 0093 already names.
2. **The pins.** `ZLIB_LICENSE` and the comment beside `EROFS_LICENSE` move with their pins; `check.go` holds the same value, which `mica-pkgcheck` compares with the `.rpm` and Arch package.

## Options considered

- **Name musl's every third-party licence.** Only the parts a build links count; the regular expression is the one such part, and it is BSD-2-Clause, already named.
- **Leave the toolchain out.** The binary carries these objects, and third-party content keeps its true licence (garamsh/discussions#9).

## Consequences

- An `.rpm` and an Arch package of `mica-guest` show the expression with `Zlib`.
- Another toolchain or libc, or a new library `mkfs.erofs` links, needs its licence read the same way.

## Signs the decision was wrong

- A zig or zlib pin moves and its notices name a licence this expression lacks.
- An SPDX validator refuses the expression.

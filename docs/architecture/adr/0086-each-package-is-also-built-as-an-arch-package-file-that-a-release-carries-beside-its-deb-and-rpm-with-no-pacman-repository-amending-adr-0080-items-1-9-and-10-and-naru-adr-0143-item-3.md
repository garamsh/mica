# ADR 0086: each package is also built as an Arch package file that a release carries beside its .deb and .rpm, with no pacman repository, amending ADR 0080 items 1, 9 and 10 and naru ADR 0143 item 3

> Status: accepted; item 4's count amended by [ADR 0090](./0090-each-vmm-ships-as-a-mica-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-micads-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md), which adds two packages
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #954. It adds a third format to the packages of [ADR 0080](./0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md), whose body is not edited, and replaces the Arch clause of item 3 of [naru ADR 0143](../naru/adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md), whose body is not edited either. The decision to ship Arch package files is sauce's, on garamsh/discussions#9 (https://github.com/garamsh/discussions/discussions/9), the comment of 2026-12-11T15:15:28Z ("micad 첫 판과 배포 방식", item 5): no pacman repository yet, and the Arch package files go into the release on the project's own page.

## Context

- **What ADR 0080 and naru ADR 0143 say.** ADR 0080 builds each package as a `.deb` and an `.rpm` (items 1 and 2), checks both (item 9) and puts the 16 files among a release's assets (item 10). naru ADR 0143 item 3 lists Arch among the first distributions "on a best-effort basis, with no release held for it", so a release carried nothing an Arch host could install.
- **What nfpm writes for Arch.** nfpm v2.48.0, which `tooling/nfpm/go.mod` pins, has an `archlinux` packager (`arch/arch.go`) that writes a zstd-compressed tar holding the files, `.PKGINFO` (name, `pkgver`, `depend`, `license` lines), `.MTREE` and, when the package has scripts, `.INSTALL`, which holds each script as a shell function: the post-install script as `post_install`, the pre-remove script as `pre_remove`, the post-remove script as `post_remove`, and `archlinux.scripts.postupgrade` as `post_upgrade`. It writes `pkgver` as the version without its pre-release (`createPkginfo`: `info.Version` and the release), so `v0.1.0-rc.1` and `v0.1.0` would both be `0.1.0-1`; it records no owner for a regular file, so pacman extracts every file as root.
- **How pacman runs the scripts and orders versions.** pacman calls `post_install <new version>` after an install, `post_upgrade <new version> <old version>` after an upgrade in place of `post_install`, and `pre_remove <old version>` and `post_remove <old version>` only for a removal, each version `<pkgver>-<pkgrel>`; its `vercmp` sorts a version that goes on with a letter (`0.1.0rc.1`) before the one that ends there (`0.1.0`), and one that goes on with a digit after it. Both facts are pacman's (`proto/proto.install` and `lib/libalpm/version.c` in its source); this session's network refuses gitlab.archlinux.org, so they were not read here, and the PC check of #954 and the distribution matrix of #958 run them on Arch.
- **The maintainer scripts.** ADR 0080 item 8's three scripts tell an install from an upgrade by their arguments: dpkg's `configure [<old version>]` and `remove` or `upgrade`, rpm's count.

## Decision

**Every package of ADR 0080 is also built, from the same nfpm description and the same files, as an Arch package `<name>-<pkgver>-1-x86_64.pkg.tar.zst`; a release carries the 24 package files among its assets; there is no pacman repository, and an Arch host installs the files with `pacman -U`.**

1. **The packages** (adds to ADR 0080 item 1). `packaging/build.sh` runs nfpm's `archlinux` packager after `deb` and `rpm` for each description in `packaging/nfpm/`. The Arch package's `pkgver` is the tag without `v` and with the pre-release's `-` dropped, so `v0.1.0-rc.1` is `0.1.0rc.1` and `v0.1.0` is `0.1.0`, and its `pkgrel` is 1. Each description takes its version from `build.sh` per format (`version_schema: none`), so nfpm writes the pre-release into `pkgver`. A tag whose pre-release starts with a digit is refused by `build.sh`, since pacman would sort it after its release. A dependency on a package of the same release names `<name>=<pkgver>-1`; `e2fsprogs` keeps its name, which Arch's package has too. The licence line is ADR 0085's value, and the packager line `garamsh <https://github.com/garamsh/mica>`.
2. **The scripts.** An Arch package runs the same three scripts, with `post_upgrade` set to the post-install script. Both scripts take pacman's argument form beside dpkg's and rpm's: a first argument that starts with a digit and holds a `-` is pacman's version, so the post-install script restarts the package's running units when a second version follows (`post_upgrade`) and not otherwise (`post_install`), and the pre-remove script disables and stops them, since pacman calls `pre_remove` only for a removal.
3. **The check** (adds to ADR 0080 item 9). `mica-pkgcheck` reads each Arch package as well (`tooling/packages/internal/pkgfile`, with the zstd decoder of `github.com/klauspost/compress`): the exact file list, modes and owners as for the other formats, each file's contents equal to the `.deb`'s, the dependencies, the licence line, and the scripts in `.INSTALL` equal to the `.deb`'s with `post_upgrade` equal to the post-install script. A directory without every package file of the version, Arch's included, fails.
4. **The release** (amends ADR 0080 item 10). `make release` copies the eight `.pkg.tar.zst` files beside the `.deb` and `.rpm` files and expects 31 assets; the release workflow expects 31 and `SHA256SUMS`, and its publishing step publishes them as it publishes every asset. SHA256SUMS, its cosign signature and the provenance cover them; the apt and dnf repositories of item 11 hold no Arch package.
5. **Arch among the distributions** (replaces naru ADR 0143 item 3's Arch clause, "on a best-effort basis, with no release held for it"). A release carries Arch package files for every package, and whether Arch is supported is item 4's test, as for the other distributions: the host check passes on its default kernel and the fleet tests run on it (#958).

## Options considered

- **nfpm's `epoch` to get the pre-release into `pkgver`.** nfpm writes the pre-release only on that path (`createPkginfo`), but `epoch` is one field for every format, so the `.deb` and `.rpm` versions would change with it.
- **A separate post-upgrade script for Arch.** It would hold the post-install script's steps a second time; the scripts already tell dpkg's and rpm's calls apart by their arguments, and pacman's form is told apart the same way.
- **A pacman repository (`repo-add`) beside the apt and dnf ones.** The owner's decision puts it off; the files of a release are installable with `pacman -U` without one.
- **Keep `version_schema: semver` and hand nfpm a version it cannot parse as semver for Arch.** nfpm would then use the string as it is, but only because a parse failed, which a change of nfpm's parser could undo silently.

## Consequences

- An Arch host installs a release's eight files, or the ones it needs, with `pacman -U`. Until #967 signs each file with a detached `.sig`, the files carry no package signature, `SHA256SUMS` with its cosign signature is what an operator checks them against, and they install only where `LocalFileSigLevel` in `pacman.conf` lets an unsigned file in; the PC check of #954 runs `pacman -U` on Arch's default configuration.
- `tooling/packages` depends on `github.com/klauspost/compress`, which Dependabot moves with the module's other dependencies.
- A pre-release tag starting with a digit (`v0.1.0-1`) no longer builds packages.
- The Arch packages install the `.deb`'s paths, `/usr/libexec/mica/micad-supervisor` among them, and, under ADR 0085, no licence file.

## Signs the decision was wrong

- pacman sorts `0.1.0rc.1` after `0.1.0`, or calls the scripts with other arguments than Context says, so an upgrade from a pre-release to its release does not happen or does not restart the units.
- An Arch host refuses or warns about a package nfpm wrote (its `.PKGINFO`, `.MTREE` or the order of its members), so `pacman -U` needs flags to install it.
- Operators on Arch ask for a repository often enough that `pacman -U` of downloaded files is the step they work around.

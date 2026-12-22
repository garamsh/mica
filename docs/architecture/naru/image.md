# Image

What `image/` builds: the guest kernel the `mica-guest` package carries, inside a pinned builder.

naru ships packages, not an image ([ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md), [ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)) and builds no host kernel ([ADR 0143](./adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md)). The host image, the Node image and the installer were removed with garamsh/mica#867.

## Current decisions

- **The guest kernel.** `make guest-kernel` writes `vmlinux` and `kernel.config` to `build/guest-kernel/kernel-guest-naru/`. `image/pkgs/kernel/Dockerfile` builds it from the longterm tarball `image/pkgs/kernel/pin.env` names by SHA-256, with `guest-naru/naru.config` merged into `tinyconfig`, and fails unless the final `.config` has a line matching each line of `guest-naru/required.txt`.
- **The build.** `image/pkgs/build.sh <out-dir>` runs `image/pkgs/docker-bake.hcl` on the host in the pinned BuildKit of `image/builder/builder.env`. `NARU_PKGS_BUILDER=<name>` builds in an existing buildx builder of that name.
- **The builder.** The kernel starts from `image/builder/Dockerfile`, and `build.sh` fails unless that stage has the config digest `builder.env` names ([ADR 0063](./adr/0063-the-image-is-built-inside-one-digest-pinned-builder-container-whose-toolchains-are-pinned-and-the-stage-2-direction-is-a-musl-toolchain-with-buildkit-built-packages.md)). `make builder-check` checks the same digest through `image/builder/run.sh`.
- **Fixed inputs.** `image/build.env` fixes `SOURCE_DATE_EPOCH` and the kernel's build stamps. The packages and the Talos extension are dated by the same `SOURCE_DATE_EPOCH`.
- **The source a release carries.** `make release` adds the kernel's source tarball, the `.config` of the built kernel, and a `git archive` of the scripts and configuration that build it (`GUEST_KERNEL_SCRIPTS` in the `Makefile`), which the GPLv2 asks of the kernel the `mica-guest` package carries (MICA ADR 0080).

## Rationale

- [ADR 0063](./adr/0063-the-image-is-built-inside-one-digest-pinned-builder-container-whose-toolchains-are-pinned-and-the-stage-2-direction-is-a-musl-toolchain-with-buildkit-built-packages.md): why one digest-pinned builder.
- [ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md): why the guest kernel ships as a package with its sources.

## Open questions

None.

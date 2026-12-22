# ADR 0143: a host runs naru when its kernel meets a checked list of conditions, and the first distributions are Debian 13, Ubuntu, Fedora and the RHEL 10 family

> Status: accepted; item 3's Arch clause replaced by [MICA ADR 0086](../../adr/0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md), under which a release carries Arch package files
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#862 with [ADR 0142](./0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md). It supersedes [ADR 0006](./0006-the-host-kernel-is-built-from-the-pinned-longterm-6-18-tarball-and-the-image-inputs-live-in-image.md) by reference and [ADR 0003](./0003-naru-deploys-and-supervises-micad-builds-both-kernels-and-carries-micads-deployment-constraints.md) item 2 in part (the host kernel); their bodies are not edited.

## Context

- **naru built the host kernel** ([ADR 0006](./0006-the-host-kernel-is-built-from-the-pinned-longterm-6-18-tarball-and-the-image-inputs-live-in-image.md), `image/pkgs/kernel/`), so each condition micad puts on it was a line of naru's configuration. With [ADR 0142](./0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md) the host kernel is the distribution's, and a condition becomes something to check on a kernel naru did not build.
- **The conditions come from MICA's documents and naru's own decisions.** [ADR 0003](./0003-naru-deploys-and-supervises-micad-builds-both-kernels-and-carries-micads-deployment-constraints.md) item 3 lists micad's: `pidfd_open`, cgroup v2 with the memory, pids and cpu controllers, Landlock ABI 6 with `landlock` in the active LSM list (Linux 6.12 or later), nf_tables with the netdev and inet families, connection tracking and NAT, and a state directory on a file system with fs-verity. naru's host mesh needs WireGuard ([ADR 0045](./0045-each-network-of-a-host-is-closed-by-default-by-an-nftables-table-hostd-writes-and-wireguard-carries-the-networks-between-hosts.md), [ADR 0113](./0113-hosts-form-a-wireguard-mesh-with-an-address-each-hosts-that-cannot-be-reached-dial-out-to-relays-and-orch-rotates-every-hosts-key-amending-adr-0045-item-5-adr-0048-item-5-and-adr-0049-item-6.md)); a VMM needs `/dev/kvm` and taps (`CONFIG_KVM`, `CONFIG_TUN` in `image/pkgs/kernel/naru.config`).
- **vhost-vsock is not one of them.** The owner's list names it. MICA's ADR 0015 lists `/dev/vhost-vsock` among the devices a VMM is not given and says Cloud Hypervisor opens none, and naru's own host configuration has no `CONFIG_VHOST_VSOCK` (`grep -r VHOST image/pkgs/kernel/` finds nothing). Requiring it would refuse hosts micad runs on.
- **The owner named the first distributions** (Discussion #3, comment 20235228).

## Decision

**A host is fit for naru when its running kernel and its state directory meet the conditions below, checked before naru's daemons start. naru supports a named set of distributions whose kernels meet them.**

1. **The conditions.**
   - Linux 6.12 or later, with Landlock ABI 6 or later and `landlock` in the active LSM list.
   - cgroup v2 as the unified hierarchy, with the `memory`, `pids` and `cpu` controllers.
   - nf_tables with the `netdev` and `inet` families, connection tracking and NAT.
   - `/dev/kvm` (KVM with VT-x or AMD-V), and `tun`.
   - WireGuard.
   - micad's state directory on a file system with fs-verity enabled: ext4 with the `verity` feature, f2fs with it, or btrfs; never XFS.
2. **One check reads them from the running host** (the kernel release, `/sys/kernel/security/lsm`, the Landlock ABI, the cgroup mount and its controllers, the devices, the modules or built-ins, the state directory's file system) and names each unmet condition with what meets it, such as the `lsm=` boot parameter that turns Landlock on. A host that fails it runs no daemon. Where the check lives and how a package runs it is garamsh/mica#863's.
3. **The first distributions.** Debian 13; Ubuntu 24.04 with its HWE kernel, and 26.04; the two latest Fedora releases; the RHEL 10 family; Arch on a best-effort basis, with no release held for it. Ubuntu 24.04's general-availability kernel is older than 6.12 and fails the check.
4. **A distribution is supported when the check passes on its default kernel and the fleet tests run on it** (garamsh/mica#864). One whose default kernel needs a boot parameter (`lsm=` with `landlock`) is supported with that parameter, and the operator documentation names it.
5. **naru builds no host kernel.** The pinned longterm tarball of ADR 0006 stays the guest kernel's source ([ADR 0144](./0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)) and nothing else.

## Options considered

- **Keep building a host kernel and ship it as a package.** It would bring back the kernel work ADR 0142 drops, and the distribution's own kernel updates would fight it.
- **Require vhost-vsock as the owner's list has it.** micad does not open it (Context), so it would refuse fit hosts for nothing.
- **No check, only documentation.** A host without Landlock or cgroup v2 fails later and deeper, in micad's supervisor or a Machine's start, where the cause is harder to read.

## Consequences

- [boundaries.md](../boundaries.md)'s obligations table reads the kernel rows as conditions of the host the operator installs, met by the distribution and checked by naru.
- micad's conditions on the guest kernel are unchanged; naru still builds that kernel.
- When micad adds a condition, the list here and the check change together, by an ADR that supersedes this one in part.

## Signs the decision was wrong

- A supported distribution's default kernel drops a condition in a point release, and operators pin kernels to keep naru running.
- The check passes and micad still refuses to start for a kernel reason the list does not name.
- Operators ask for a distribution whose kernel cannot meet the list, often enough that naru ships a host kernel again.

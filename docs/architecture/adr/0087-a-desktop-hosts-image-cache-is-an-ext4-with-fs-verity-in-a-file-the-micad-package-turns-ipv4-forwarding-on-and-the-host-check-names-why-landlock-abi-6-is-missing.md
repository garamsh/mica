# ADR 0087: a desktop host's image cache is an ext4 with fs-verity in a file, the micad package turns IPv4 forwarding on, and the host check names why Landlock ABI 6 is missing

> Status: accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #957. It amends [ADR 0008](./0008-fs-verity-on-the-host-guards-every-read-of-a-machineimage.md)'s "Where the cache lives" and item 1 of [naru ADR 0143](../naru/adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md) (the state directory's condition, and one condition added), as that ADR's Consequences ask of a new condition; neither body is edited. The owner's decision behind it is on garamsh/discussions#9 (https://github.com/garamsh/discussions/discussions/9), the comment of 2026-12-11T15:15:28Z, item 1: garam turns micad on at its first run with the user's administrator consent, on the user's own PC, and runs without micad where the user declines or the PC has no KVM.

## Context

- **A desktop is not the server ADR 0143 had in view.** The PCs garam runs on are Ubuntu and Fedora desktops. Three of the host's conditions read otherwise there than on a server installed for naru.
- **fs-verity.** ADR 0008 requires micad's state directory on ext4 or f2fs with the `verity` feature, or on btrfs, and micad refuses to start where its image cache cannot enable fs-verity (`daemon/internal/imagestore/imagestore.go`, `New`). Ubuntu's installer makes the root file system ext4, and the ext4 features of Ubuntu 24.04's `/etc/mke2fs.conf` (e2fsprogs 1.47.0-2.4~exp1ubuntu4.1) do not include `verity`, so `/var/lib/mica` on it takes no fs-verity. Turning the feature on is `tune2fs -O verity` on an unmounted device (`docs/operations/naru/check-a-host.md` before this ADR), which for the root file system means booting another system. Fedora Workstation's root is btrfs since Fedora 33 (https://fedoraproject.org/wiki/Changes/BtrfsByDefault), which takes fs-verity on a kernel built with `CONFIG_FS_VERITY`.
- **Only the image cache needs fs-verity.** The Image Store enables and measures fs-verity in `images/` under the state directory alone (`daemon/internal/imagestore`); the database, `disks/`, `snapshots/`, `disk-snapshots/`, `boot-sets/` and `conversions/` need none. The Image Store renames only within `images/` (`durable.go`, `publish.go`), and `daemon/internal/app/storage.go`'s checks of a shared file system name `disks/`, `snapshots/`, `disk-snapshots/` and the run directories, not `images/`.
- **Forwarding.** micad writes no sysctl and refuses to start while forwarding is off for a family its configuration serves (`daemon/internal/hostnet/forwarding.go`, `runtime.md` §Network). The packages' template, `packaging/micad.json.tmpl`, serves IPv4. A desktop distribution leaves `net.ipv4.ip_forward` at 0 unless something sets it, and nothing in the packages did, so a packaged micad there did not start. ADR 0143's list does not name forwarding, so the host check passed such a host.
- **IPv6 forwarding is not the same switch on a desktop.** Linux's `accept_ra` of 1, the default, accepts router advertisements only while forwarding is off (the kernel's `Documentation/networking/ip-sysctl.rst`, `accept_ra`), so `net.ipv6.conf.all.forwarding = 1` stops a desktop's interfaces from taking the addresses and routes its router advertises.
- **Landlock ABI 6.** micad's supervisor confines each VMM with Landlock ABI 6's scoping of abstract Unix sockets and signals (`daemon/internal/supervisor/landlock.go`), and micad refuses to start below it. Ubuntu 24.04's general-availability kernel is 6.8, and its HWE kernel was 6.11 until 24.04.3 moved it to 6.14 (Ubuntu's announcement, https://discourse.ubuntu.com/t/kernel-hwe-update-for-the-upcoming-noble-24-04-3-point-release/62259); ABI 6 came with Linux 6.12 (ADR 0143 item 1). The check said "the kernel reports Landlock ABI 5: Linux 6.12 or later has ABI 6", which names neither what is lost nor what mends it on that distribution, and it told a kernel built without Landlock to add `landlock` to `lsm=`, which turns nothing on for such a kernel.

## Decision

**Where the state directory's file system takes no fs-verity, micad's image cache is an ext4 with the `verity` feature in a sparse file of the state directory, mounted at the cache by a unit the micad package ships; the micad package turns IPv4 forwarding on with a sysctl.d file, and the host check reads it; the host check says which of three causes keeps Landlock ABI 6 from a kernel and what mends it.**

1. **The image cache's file system** (amends ADR 0008's "Where the cache lives" and ADR 0143 item 1's last condition).
   - The condition is on the image cache, `images/` under the state directory, not on the whole state directory: its file system takes fs-verity. A state directory on such a file system meets it as before.
   - Where it does not, the cache is an ext4 made with `-O verity` in the file `/var/lib/mica/images.ext4`, sparse, 64 GiB unless the operator asks for another size of at least 8 GiB (the template's conversion output, which a pull stages in the cache), mode 0600.
   - The micad package ships `var-lib-mica-images.mount`, which loop-mounts that file at `/var/lib/mica/images` with `nodev,nosuid,noexec`, and is skipped when the file does not exist (`ConditionPathExists=`). `micad.service` and `mica-host-check.service` have `RequiresMountsFor=/var/lib/mica/images`, so the cache is mounted before either runs, at every boot.
   - `mica host image-cache` makes the file and starts the unit. It does nothing where the cache's file system takes fs-verity, only starts the unit where the file exists, and refuses to mount over a cache directory that holds entries. It gives the mounted root mode 0700 and confirms that it takes fs-verity.
   - The unit and the command serve the packages' state directory, `/var/lib/mica`. A host whose template names another mounts its own.
2. **Forwarding** (adds a condition to ADR 0143 item 1).
   - The micad package installs `/usr/lib/sysctl.d/60-mica.conf` with `net.ipv4.ip_forward = 1`, which `systemd-sysctl` applies at every boot. Its post-install script applies it at once by name, `/usr/lib/systemd/systemd-sysctl 60-mica.conf`, so that a file of that name in `/etc/sysctl.d` replaces it, as `sysctl.d(5)` lets an administrator replace a vendor file.
   - IPv6 forwarding is left as the host has it, for the reason in Context. A host whose micad serves IPv6 sets it.
   - The host check reads `/proc/sys/net/ipv4/ip_forward` as the condition "IPv4 forwarding", after NAT, and names the file and the command that applies it when it reads otherwise than 1.
   - micad itself still writes no sysctl: the switch is the package's, which the operator installs and removes.
3. **Landlock** (how ADR 0143 item 2's check names the condition). The check reports one cause:
   - a kernel built without `CONFIG_SECURITY_LANDLOCK`, read from the kernel's configuration, where no boot parameter helps;
   - Landlock built in and outside the active LSM list, with the `lsm=` value that adds it;
   - an ABI below 6, naming the ABI the kernel reports, the scoping it lacks, and that micad refuses to start without it.

   Where `/etc/os-release` (or `/usr/lib/os-release`) names Ubuntu 24.04, the check names the HWE kernel package, `linux-generic-hwe-24.04`, for an ABI below 6 and for a kernel older than 6.12, in place of the general advice.

## Options considered

- **The whole state directory on the ext4 in a file.** One file system for everything, but the Machines' root disks and snapshots would then sit in a file system inside a file, with its size as their ceiling, for a need only `images/` has.
- **The whole state directory on btrfs**, as the issue names. A desktop on ext4 has no btrfs to put it on without a partition or a btrfs in a file, which is the chosen design with another file system and with every Machine's disk inside it. A host already on btrfs meets the condition with nothing made, as item 1 says.
- **dm-verity on the host, or fs-verity dropped**, superseding ADR 0008. ADR 0008 weighed dm-verity on the host and turned it down for the devices it adds per image; one loop device for the whole cache is the cost of the chosen design instead, and dropping integrity is not this issue's to decide.
- **A mount unit `mica` writes for any state directory**, named by the path's escaping. It serves a template the packages do not ship, at the cost of writing and enabling units from a program; the static unit is checked by `systemd-analyze verify` with the packages.
- **`net.ipv6.conf.all.forwarding = 1` beside IPv4's.** It cuts a desktop's own IPv6 (Context).
- **micad setting forwarding at its start.** `runtime.md` §Network keeps host-wide sysctls out of micad, since a switch it flipped would outlive it; a package's sysctl.d file goes with the package.

## Consequences

- A desktop on ext4 or XFS runs micad after `mica host image-cache`, with no repartitioning; garamsh/mica#955's set-up command runs it.
- The image cache's space is the sparse file's, taken from the host's file system as images are written; a host file system that fills fails the cache's writes. A larger cache is a new file: the command does not grow one.
- Removing the micad package leaves `/var/lib/mica/images.ext4`, as it leaves the rest of the state directory.
- The host check has 14 conditions, and `mica-host-check.service` refuses a host with IPv4 forwarding off, which micad would refuse at its start.
- The check's advice for Ubuntu 24.04 names a package of that distribution; another distribution's package is named only when an ADR adds it.

## Signs the decision was wrong

- Images outgrow the 64 GiB default on desktops often enough that operators make the file again, and growing it should be the command's.
- The loop device's buffered I/O under ext4 under the host's file system slows a Machine's boot or its reads enough that the image cache should move to the host's file system after all.
- A desktop's network manager or firewall turns IPv4 forwarding off again after boot, so the check passes at boot and micad fails later.
- RHEL 10 family kernels report Landlock in a way none of the three causes names.

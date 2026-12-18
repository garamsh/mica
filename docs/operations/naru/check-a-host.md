# Check a host

How an operator checks that a Linux host meets the conditions naru runs under, and what to change when one is missing. [naru ADR 0143](../../architecture/naru/adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md) decides the conditions; [config.md](../../architecture/naru/config.md) §Operator tooling: mvmctl says what the command reads.

## Run the check

On the host itself, as root:

```
mvmctl host check --state-dir <state-dir>
```

`<state-dir>` is the `state_dir` of mvmd's configuration; it is `/var/lib/mvmd` when the flag is left out. The check makes one file in its image cache, `images` under it, turns fs-verity on for it and removes it; where the directory does not exist yet, it does that in the nearest directory above it that does, and says so. It needs no client file and calls no daemon.

`--image-integrity` is the `image_store.integrity` of mvmd's configuration, `fs-verity` when the flag is left out. With `--image-integrity digest-at-pull` the check tries no fs-verity file and prints the image cache as `warning`, met, with what that mode does not check: no read of an image is checked after the check before its boot ([ADR 0171](../../architecture/adr/0171-an-operator-may-choose-an-image-cache-checked-by-a-digest-taken-at-pull-on-a-node-whose-kernel-has-no-fs-verity-amending-adr-0008.md) item 6).

It prints one line per condition, `ok`, `warning` or `missing`, and for a missing one what it found and what meets it. It exits 0 when every condition is met, a warning included, and 1 with a last line naming each missing one. A package host runs it before its daemons start ([naru ADR 0144](../../architecture/naru/adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md) item 4), so a daemon that does not start has the same lines in its journal.

## What meets each condition

| Condition | What meets it when it is missing |
|---|---|
| Linux 6.12 or later | A 6.12 or later kernel. Ubuntu 24.04's general-availability kernel (6.8) is older, and so was its HWE kernel before 24.04.3 (6.11): `apt install linux-generic-hwe-24.04` and boot it; the check names the package on Ubuntu 24.04. |
| Landlock ABI 6 or later, with landlock in the active LSM list | The line says which of three it is. A kernel built without `CONFIG_SECURITY_LANDLOCK`: another kernel, since no boot parameter turns it on. Landlock outside the active LSM list: `landlock` in the `lsm=` boot parameter, added to the list the check prints. An ABI below 6, which lacks the scoping of abstract Unix sockets and signals mvmd confines each VMM with: a 6.12 or later kernel, as above. |
| cgroup v2 as the unified hierarchy at `/sys/fs/cgroup` | The boot parameter `systemd.unified_cgroup_hierarchy=1`. |
| The cgroup controllers memory, pids, cpu | No `cgroup_disable=` for the controller on the kernel's command line; some kernels need `cgroup_enable=` for it. |
| nf_tables, its netdev and inet families, connection tracking, NAT | A kernel built with the option the line names, and, for one built as a module (`=m`), the distribution's package of the kernel's modules installed. |
| IPv4 forwarding, `net.ipv4.ip_forward = 1` | The mvmd package's `/usr/lib/sysctl.d/60-mvmd.conf`, which sets it at boot and which its install applies; `/usr/lib/systemd/systemd-sysctl 60-mvmd.conf` applies it now. A file of `/etc/sysctl.d` that sets it to 0 wins over it. |
| `/dev/kvm` | VT-x or AMD-V turned on in the firmware, or nested virtualization where the host is itself a virtual machine; then `kvm_intel` or `kvm_amd` loaded. |
| tun, WireGuard | As for nf_tables: the option built in, or its module installed. |
| mvmd's image cache on a file system with fs-verity | For the state directory `/var/lib/mvmd`, on a host whose file system has no fs-verity (a desktop's ext4, or XFS): `mvmctl host image-cache`, which puts the cache on an ext4 with the `verity` feature in the file `/var/lib/mvmd/images.ext4`, mounted by the mvmd package's `var-lib-mvmd-images.mount` ([ADR 0087](../../architecture/adr/0087-a-desktop-hosts-image-cache-is-an-ext4-with-fs-verity-in-a-file-the-mvmd-package-turns-ipv4-forwarding-on-and-the-host-check-names-why-landlock-abi-6-is-missing.md)). Otherwise the state directory on ext4 with the `verity` feature (`tune2fs -O verity` on the unmounted device), on f2fs made with `mkfs.f2fs -O verity`, or on btrfs. Either needs a kernel built with `CONFIG_FS_VERITY`. On a node whose kernel has none, such as a Talos node with the stock kernel, the operator may set `image_store.integrity` to `digest-at-pull` instead and check with `--image-integrity digest-at-pull`, at weaker integrity ([ADR 0171](../../architecture/adr/0171-an-operator-may-choose-an-image-cache-checked-by-a-digest-taken-at-pull-on-a-node-whose-kernel-has-no-fs-verity-amending-adr-0008.md)). |

The check reads the kernel's configuration from `/proc/config.gz`, `/boot/config-<release>` or `/lib/modules/<release>/config`. A host with none of them misses every condition read from it, and the line says so: install the kernel's config file, or load the `configs` module.

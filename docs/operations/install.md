# Installing MICA on a host

The steps that put micad on a host and start it: the host's needs, the packages, or what to place where by hand, the configuration, the unit, and the first start.

On a Kubernetes node, the node agent runs micad as its handlers: [kubernetes-node.md](./kubernetes-node.md).

Checked as `README.md` states. A step marked "read" rests on reading the code at that commit and was not run.

## Contents
- The host's needs
- Install the packages
- Place the files
- Write the configuration
- Install the unit
- Offer boot sets
- Start it and check it
- Give its Machines a way out

## The host's needs

micad refuses to start where one of these is missing, and says which.

| Need | Why | Source |
|---|---|---|
| Linux with cgroup v2 mounted at `/sys/fs/cgroup`, and Landlock ABI 6 | The supervisor confines each VMM with them; micad refuses to start on a kernel without Landlock ABI 6 | `docs/architecture/runtime.md` §VMM confinement; `daemon/internal/supervisor/landlock.go:65` (read) |
| `/dev/kvm` and `/dev/net/tun` | A VMM needs the first, and a Machine's tap needs the second | `daemon/internal/firecracker/describe.go` `process` (read) |
| Root with the fifteen capabilities `micad.service` bounds it to, `CAP_SYS_ADMIN`, `CAP_SYS_PTRACE` and `CAP_NET_ADMIN` among them | The supervisor's PID namespace and the VMM's root, confirming that a namespace has ended, the taps and the nftables table, the change to the Machine's user, and virtiofsd | `docs/architecture/runtime.md` §Privileges; `packaging/systemd/micad.service` (the e2e tests run micad with the unit's set) |
| `net.ipv4.ip_forward` and `net.ipv6.conf.all.forwarding` at 1, for each family the node serves | micad writes no sysctl and refuses to start on a served family that reads otherwise; the micad package's `/usr/lib/sysctl.d/60-mica.conf` sets IPv4's, and IPv6's is the host's | `docs/architecture/runtime.md` §Network (read) |
| The image cache, `images/` of the state directory, on ext4 or f2fs with the `verity` feature, or on btrfs; on a host without, the ext4 in a file that `mica host image-cache` makes | The image cache is guarded by fs-verity, and micad refuses to start where it cannot enable it, unless the operator sets `image_store.integrity` to `digest-at-pull` on a kernel without fs-verity (ADR 0171) | `docs/architecture/image.md` §Integrity (read) |
| `disks/`, `snapshots/` and `disk-snapshots/` of the state directory on one file system, with the Machines' run directories | A snapshot is taken in by rename and a disk snapshot by clone | `docs/architecture/runtime.md` §State and stability (read) |
| `mkfs.ext4` | A root disk is formatted with it; micad runs it with `-V` at start | `daemon/internal/app/config.go` `DiskConfig` (read) |
| `nft`'s kernel side (nf_tables) | micad owns one table, `mcad`, and changes it by transactions | `docs/architecture/runtime.md` §Network (read) |

micad and its supervisors run as root, and the unit keeps no capability beyond the fifteen; a unit of the operator's own that runs micad keeps at least those ([runtime.md](../architecture/runtime.md) §Privileges says what each is for).

## Install the packages

A release carries micad and its tools as `.deb` and `.rpm` packages for x86_64 ([ADR 0080](../architecture/adr/0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md)), and the same packages for Arch as `.pkg.tar.zst` files ([ADR 0086](../architecture/adr/0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md)). With them, this section replaces Place the files and Install the unit below; Write the configuration still says what each section of the configuration decides. (run in CI for the `.deb` files: `make test-host-upgrade` installs a release's on an Ubuntu host and takes steps 2 to 6 below, with each VMM. The `.rpm` and Arch packages were built, inspected and checked with `systemd-analyze verify`, and their scripts run with a stand-in `systemctl` as rpm and pacman call them, but not installed on a host.)

| Package | Installs |
|---|---|
| `mica` | `mica`, the slice `mica.slice` and `mica-host-check.service`, which runs `mica host check` ([naru/check-a-host.md](./naru/check-a-host.md)) |
| `mica-guest` | the guest kernel and its `.config`, the Guest Agent's and the converter's initrds, and `guest.json`, under `/usr/lib/mica/guest/` |
| `micad` | `micad`, `/usr/libexec/mica/micad-supervisor`, `micad.service`, the example template `/usr/share/mica/micad.json.tmpl`, `var-lib-mica-images.mount`, which mounts the image cache from `/var/lib/mica/images.ext4` where that file exists, and `/usr/lib/sysctl.d/60-mica.conf`, which turns IPv4 forwarding on and which the install applies ([ADR 0087](../architecture/adr/0087-a-desktop-hosts-image-cache-is-an-ext4-with-fs-verity-in-a-file-the-micad-package-turns-ipv4-forwarding-on-and-the-host-check-names-why-landlock-abi-6-is-missing.md)); it depends on `mica-vmm-firecracker` |
| `mica-vmm-firecracker` | Firecracker as its upstream release publishes it, `/usr/lib/mica/vmm/firecracker/firecracker`, with `vmm.json` beside it naming its path, SHA-256 and version, and the release's `LICENSE`, `NOTICE` and `THIRD-PARTY` in `/usr/share/doc/mica-vmm-firecracker/` ([ADR 0090](../architecture/adr/0090-each-vmm-ships-as-a-mica-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-micads-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md)); it depends on `mica` |
| `mica-vmm-cloud-hypervisor` | Cloud Hypervisor's static build, `/usr/lib/mica/vmm/cloud_hypervisor/cloud-hypervisor`, with its `vmm.json` and the licence texts its licence names in `/usr/share/doc/mica-vmm-cloud-hypervisor/`; only for a host that runs the `cloud-hypervisor` Driver, and it depends on `micad` |
| `mica-node` | not for a MICA host: the containerd shim `containerd-shim-mica-v2`, the shim configurations of the runtime handlers `mica-light` and `mica-computer`, the containerd 2 drop-in `/etc/containerd/conf.d/20-mica.toml` that adds them and the k3s template of the same, for a Kubernetes node that is not Talos ([kubernetes-node.md](./kubernetes-node.md)) |

Every package of a release depends on the others it needs at that exact version, so install them from one release. The two VMM packages carry the upstream binaries that `tooling/firecracker/fetch.sh` and `tooling/cloud-hypervisor/fetch.sh` pin and verify, under their upstream licence, `Apache-2.0 AND BSD-3-Clause`; the other packages' licence is ADR 0085's.

1. **Fetch the release's files** from the release store, `https://dl.garam.sh/mica/<tag>/`, and check them: the signing key against the fingerprint garam.sh publishes, `SHA256SUMS` with that key's signature `SHA256SUMS.asc` (and with cosign's, as Place the files below says), then each file against `SHA256SUMS`. `https://dl.garam.sh/mica/index.json` lists the releases: each entry has the `version`, whether it is a `prerelease`, the `commit`, and its `files` with their `name`, `size` and `sha256`. Nothing is installed from GitHub. A release that is not a pre-release is also in the signed apt and dnf repositories at `https://dl.garam.sh/mica/apt/` ([ADR 0116](../architecture/adr/0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md)), which hold every such release, so a host installs and upgrades it with its package manager; there is no pacman repository. The key of the repositories is the same `mica.asc`, and `https://dl.garam.sh/signing-key.asc` serves it too. Compare its fingerprint with garam.sh's first, then:

   ```
   # apt
   curl -fsSL https://dl.garam.sh/mica/apt/mica.gpg | sudo tee /usr/share/keyrings/mica.gpg >/dev/null
   gpg --show-keys --with-fingerprint /usr/share/keyrings/mica.gpg
   curl -fsSL https://dl.garam.sh/mica/apt/mica.sources | sudo tee /etc/apt/sources.list.d/mica.sources >/dev/null
   sudo apt update && sudo apt install micad
   # dnf; it asks to import the key, whose fingerprint is the one compared
   sudo curl -fsSL -o /etc/yum.repos.d/mica.repo https://dl.garam.sh/mica/apt/mica.repo
   sudo dnf install micad
   ```

   A pre-release is in neither; install it from its files, as the rest of this step and step 2 say. For example, the Debian packages of `v0.5.0`:

   ```
   tag=v0.5.0
   base=https://dl.garam.sh/mica/$tag
   mkdir mica-$tag && cd mica-$tag
   curl -fsSLO "$base/SHA256SUMS" -O "$base/SHA256SUMS.asc" -O "$base/SHA256SUMS.sigstore.json" -O "$base/mica.asc"
   gpg --show-keys --with-fingerprint mica.asc
   ```

   `mica.asc` is the project's signing key ([ADR 0106](../architecture/adr/0106-every-package-file-of-a-release-is-signed-with-the-projects-openpgp-key-an-rpm-signature-in-each-rpm-a-detached-sig-beside-each-arch-package-and-sha256sums-asc-over-the-rest-amending-adr-0080-items-10-and-11.md)). The fingerprint `gpg` prints must be the one garam.sh publishes for it, character for character; if it is not, stop: nothing in the release can then be trusted, whatever its signatures say. Then check `SHA256SUMS` with that key, and cosign's signature as Place the files below says:

   ```
   gpg --import mica.asc
   gpg --verify SHA256SUMS.asc SHA256SUMS
   ```

   `gpg` prints `Good signature` from the key whose fingerprint was compared; its warning that the key is not certified with a trusted signature only says no key of the user's own has signed it. `SHA256SUMS` lists every file of the release with its SHA-256, so it vouches for the `.deb` files, which carry no signature of their own, and for the `.rpm` and Arch package files beside their own signatures. Fetch the files the host needs by the names `SHA256SUMS` lists: `grep '\.deb$' SHA256SUMS | cut -c67- | while read -r f; do curl -fsSLO "$base/$f"; done`, and `sha256sum --check --ignore-missing SHA256SUMS`. A pre-release that was published before the key existed has no `SHA256SUMS.asc` or `mica.asc`, and the run that published it said so; its files are checked with cosign's signature alone.
2. **Install** what the host runs, from the files of step 1: `micad` and what it depends on (`mica-vmm-firecracker`, `mica`, `mica-guest`). `apt install ./mica_<version>_amd64.deb ./mica-guest_<version>_amd64.deb ./mica-vmm-firecracker_<version>_amd64.deb ./micad_<version>_amd64.deb`, or `dnf install ./*.rpm`. On Arch: `pacman -U ./mica-<pkgver>-1-x86_64.pkg.tar.zst ./mica-guest-<pkgver>-1-x86_64.pkg.tar.zst ./mica-vmm-firecracker-<pkgver>-1-x86_64.pkg.tar.zst ./micad-<pkgver>-1-x86_64.pkg.tar.zst`, where `<pkgver>` is the tag without `v` and with the pre-release's `-` dropped (`v0.1.0-rc.1` is `0.1.0rc.1`). Each package file carries a signature by the key of step 1, which the package manager checks once the host trusts the key: on an rpm host, `rpm --import mica.asc` once, then `rpm -K ./*.rpm` reports `digests signatures OK` for each file before `dnf install`; on Arch, fetch each package's `<file>.pkg.tar.zst.sig` beside it (`SHA256SUMS` lists them), add the key to pacman's keyring and sign it locally once, `pacman-key --add mica.asc` and `pacman-key --lsign-key <fingerprint>` with the fingerprint compared in step 1, and `pacman -U` then checks each file's `.sig` and refuses one that is not the key's. A `.deb` is checked through `SHA256SUMS`, as step 1 does. Installing starts nothing and enables nothing.
3. **The VMM came with micad.** `mica-vmm-firecracker` installed Firecracker, and the example template names it as `{{json .vmm.firecracker.path}}` and `{{json .vmm.firecracker.sha256}}`, which its `vmm.json` fills (run in CI). For Cloud Hypervisor, install `mica-vmm-cloud-hypervisor` too, and in the template set `"driver": "cloud-hypervisor"` and replace the `firecracker` section with a `cloud_hypervisor` section of the same fields whose binary is `{{json .vmm.cloud_hypervisor.path}}` and digest `{{json .vmm.cloud_hypervisor.sha256}}`.
4. **Write micad's template.** Copy `/usr/share/mica/micad.json.tmpl` to `/etc/mica/micad.json.tmpl` and set the network and the rest as Write the configuration below says. Leave the `{{json ...}}` actions: at each start of `micad.service`, `mica gen micad-config` executes the template over `/usr/lib/mica/guest/guest.json`, with the key `vmm` holding each `/usr/lib/mica/vmm/<key>/vmm.json` by its directory's name, and writes `/run/mica/config.json`, so the guest kernel's and initrds' paths and digests are always those of the installed `mica-guest`, and the VMM's those of the installed VMM package. A key the manifests lack, such as `.vmm.cloud_hypervisor` on a host without its package, a VMM directory without a readable `vmm.json`, or a result that is not JSON, fails the start with the reason in the journal. The template keeps the supervisors in `/sys/fs/cgroup/mica-supervisors` and the VMMs in `/sys/fs/cgroup/mica-vmm`, top-level cgroups outside every unit, which is what keeps Machines running across a restart of micad; change them only to other paths outside every unit.
5. **Give the image cache fs-verity** where the host's file system has none, such as a desktop's ext4: `mica host image-cache`. It makes `/var/lib/mica/images.ext4`, a sparse 64 GiB ext4 with the `verity` feature (`--size-gib` for another size), and mounts it at `/var/lib/mica/images` with `var-lib-mica-images.mount`, which mounts it again at every boot before micad and the host check run. On a host whose file system takes fs-verity it does nothing. (run in CI on an ext4 host.)
6. **Check the host and start micad:**

   ```
   systemctl start mica-host-check
   systemctl status mica-host-check
   systemctl enable --now micad
   ```

   `micad.service` requires `mica-host-check.service`, so a host that misses a condition does not start it, and `journalctl -u mica-host-check` holds the check's lines. The check reads micad's state directory at `/var/lib/mica`; a host whose template names another adds a drop-in that runs `mica host check --state-dir <dir>`.

Then check it as Start it and check it below says.

## Place the files

Without the packages, build the two binaries from `daemon/` with the Go toolchain `go.work` names, or take them from a release. Run:

```
cd daemon
go build -o /opt/mica/micad ./cmd/micad
go build -o /opt/mica/micad-supervisor ./cmd/micad-supervisor
```

(read) A release of MICA (tagged `v*`; a tag with a `-` is a pre-release), published at `https://dl.garam.sh/mica/<tag>/` as step 1 of Install the packages says, carries `micad`, `micad-supervisor`, the Guest Agent's initrd and the converter's initrd for linux/amd64, named `<name>-<tag>-linux-amd64`, with `SHA256SUMS`, its signature by the project's key `SHA256SUMS.asc`, the key `mica.asc` and cosign's signature `SHA256SUMS.sigstore.json`. Compare the key's fingerprint with garam.sh's as step 1 of Install the packages says, then verify the signatures and the files before placing them:

```
gpg --verify SHA256SUMS.asc SHA256SUMS
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/garamsh/mica/.github/workflows/release.yml@refs/tags/<tag>" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
sha256sum --check SHA256SUMS
```

Outside its packages, the release carries no kernel, VMM binary or boot set: those stay the files the configuration pins. `.github/workflows/release.yml` makes the release and puts it in the release store, and `make release VERSION=<tag>` builds its assets.

Place beside them, each at an absolute path of its own, the files the configuration pins: the VMM binary (Firecracker or Cloud Hypervisor), the guest kernel and initrd, the converter's kernel and initrd, and the kernel and initrd of each boot set. Take each file's digest with `sha256sum`; the configuration names it, micad checks it at start, and the supervisor checks it before every boot.

The state directory is created if it is absent, mode 0700 (`daemon/internal/boltstore/boltstore.go:36`). The socket's directory is created with any missing parent if it is absent, mode 0750 and of `socket.group` when one is set (`daemon/internal/app/socket.go`); a directory that exists is left as it is.

## Write the configuration

The configuration is one JSON file, `micad -config <file>`. A field micad does not know is an error, so a misspelling is not ignored (`daemon/internal/app/config.go` `ParseConfig`, run). This example is for Firecracker, with its digests made up; micad's parser accepted it as written:

```json
{
  "socket": {"path": "/run/mica/micad.sock", "mode": "0660", "group": "mica-clients"},
  "state_dir": "/var/lib/mica",
  "driver": "firecracker",
  "vmm_uid_range": {"first": 100000, "count": 4096},
  "firecracker": {
    "binary": "/opt/mica/firecracker",
    "binary_sha256": "1111111111111111111111111111111111111111111111111111111111111111",
    "kernels": {"default": {"path": "/opt/mica/vmlinux", "sha256": "2222222222222222222222222222222222222222222222222222222222222222"}},
    "default_kernel": "default",
    "initrd": "/opt/mica/guest-agent-initrd.cpio",
    "initrd_sha256": "3333333333333333333333333333333333333333333333333333333333333333",
    "boot_sets": {
      "os": {
        "kernel": {"path": "/opt/mica/os-vmlinux", "sha256": "4444444444444444444444444444444444444444444444444444444444444444"},
        "initrd": {"path": "/opt/mica/os-initrd.cpio", "sha256": "5555555555555555555555555555555555555555555555555555555555555555"}
      }
    }
  },
  "conversion": {
    "kernel": "/opt/mica/converter-vmlinux",
    "kernel_sha256": "6666666666666666666666666666666666666666666666666666666666666666",
    "initrd": "/opt/mica/converter-initrd.cpio",
    "initrd_sha256": "7777777777777777777777777777777777777777777777777777777777777777",
    "converter": "mica-converter-1",
    "vcpus": 2,
    "memory_bytes": 2147483648,
    "output_bytes": 8589934592,
    "name_set_bytes": 67108864,
    "limit": "10m"
  },
  "disk": {"mkfs": "/usr/sbin/mkfs.ext4"},
  "supervision": {
    "binary": "/opt/mica/micad-supervisor",
    "cgroup": "/sys/fs/cgroup/mica-supervisors",
    "vmm_cgroup": "/sys/fs/cgroup/mica-vmm"
  },
  "network": {
    "ipv4_prefix": "10.77.0.0/24",
    "ipv4_gateway": "10.77.0.1",
    "resolvers": ["10.77.0.1"]
  }
}
```

What each section decides:

| Section | Notes |
|---|---|
| `socket` | The socket's file permissions are the only authentication, so `mode` and `group` name who may call micad. The group must exist. The path is bound as written, and `<path>.fd` beside it, where the runtime API gives descriptors; a path over 104 bytes is refused. |
| `state_dir` | Absolute. Holds `micad.db` and the directories in [README.md](./README.md) §What micad keeps. |
| `driver` | `firecracker`, `cloud-hypervisor` or `memory`. A real Driver needs the `supervision`, `conversion`, `disk` and `network` sections, and the `memory` Driver refuses the `disk`, `conversion` and `registry` sections; the `memory` Driver runs no VMM and is for development (`daemon/internal/app/config.go` `check`, read). |
| `vmm_uid_range` | The UIDs and GIDs micad gives to Machines and to converters, one each. The first is not zero, and the count bounds the Machines the node holds. Choose a range no account of the host uses. |
| `firecracker` or `cloud_hypervisor` | The pinned binary, kernels by name, the default kernel, the guest initrd, and boot sets by name. At least one kernel; the default is one of them. |
| `conversion` | The converter's kernel and initrd, its size and its time limit. There is no default: a converter too small for an image fails the pull. |
| `supervision` | `binary` is the supervisor. `cgroup` must exist when it is set, and puts each supervisor outside micad's cgroup, which the unit below relies on. `vmm_cgroup` is made by micad. |
| `network` | The prefixes the node serves (IPv4, IPv6 or both), the Machines' gateway, the resolvers, and in `gateway` the egress gateway, without which a Machine reaches nothing (§Give its Machines a way out). A real Driver requires it. |
| `host_directory` | Optional, and only with the `cloud-hypervisor` driver: `root`, an absolute clean path other than `/`, below which a Machine may be given one directory of the host, and `virtiofsd`, the absolute path of the host's `virtiofsd` (the distribution's package; `/usr/lib/virtiofsd` or `/usr/libexec/virtiofsd`). Without it a create that names a host directory is refused. The guest kernel needs `CONFIG_FUSE_FS` and `CONFIG_VIRTIO_FS`, which the packaged one has ([ADR 0110](../architecture/adr/0110-a-machine-on-a-single-host-has-one-host-directory-attached-through-a-virtiofsd-of-its-own-that-sees-only-that-directory.md)). |
| `layers` | Optional: `directory`, an absolute clean path on the state directory's file system, where the plugin layer of the digest `sha256:<hex>` is the file `<hex>`, readable by all and writable by its owner alone ([ADR 0180](../architecture/adr/0180-a-plugin-layer-is-a-read-only-file-named-by-its-digest-that-many-machines-attach-and-the-runtime-api-applies-plugins-and-starts-with-hardware-amending-adr-0009.md)). The node agent's plugin cache is such a directory. Without it the layer calls and Apply plugins are refused. |
| `shared_memory` | Optional: `directory`, an absolute clean path other than `/`, which micad makes and mounts a tmpfs in for each Machine, and `max_bytes`, the most memory all Machines share with the host together, at least 1. The memory the node reports is less by `max_bytes`. A micad in a container needs the directory on a mount that propagates to the host (`Bidirectional`), or the Machines that run lose it when the container starts again. The directory is empty or absent at first and one micad's alone: micad marks it with its `state_dir`, and refuses to start on one another micad marked or runs with, and on one that holds anything else. To change `state_dir`, remove the directory's `.owner` while no micad runs with it. What a reader still holds of an earlier run counts against `max_bytes`. Without the section the calls on shared memory are refused. To take it out, first detach the shared memory of each Machine that has some, or delete the Machine, and then remove the section and start micad again: micad refuses to start without the section while a Machine has shared memory, and names the Machines ([ADR 0243](../architecture/adr/0243-a-machines-shared-memory-is-made-anew-at-each-start-and-restore-its-record-and-snapshots-keep-only-the-size-and-a-node-has-it-only-by-its-configuration.md)). |
| `registry` | Optional: a credentials file, credential helpers and a CA bundle, which are read at each pull, so a change reaches the next pull without a restart, and `mirrors`, such as `{"registry.example.com": ["https://mirror.example.internal"]}`: the servers asked, in order, for an image before its registry, each `http://host[:port]` or `https://host[:port]`. The registry still says whether a pull may read the image and whether its repository holds each blob, and serves what no mirror does. A mirror gets no credential a call brings; over HTTPS it gets the node's own for the mirror's host, over HTTP none; and `layer_directory` with `layer_directory_registries`: a directory of blobs, as containerd's content store lays them out, that the layers of the listed registries' images are read from (`docs/architecture/runtime.md` §Registry access). |
| `image_store` | Optional, and only with a real driver: `integrity`, `fs-verity` (the default) or `digest-at-pull`, and `rehash_on_boot`, a boolean for `digest-at-pull` only. `digest-at-pull` is for a node whose kernel has no fs-verity: a pull records the image file's SHA-256 with its mode, owner, size and modification time, and each boot checks them, or with `rehash_on_boot` the whole file. No read is checked after that, so a block changed on disk, by a disk fault or by anyone with root on the host, reaches the guest unnoticed, and root can restore a modification time; micad logs a warning at every start. An image pulled under the other mode is refused at boot until it is removed and pulled again (`docs/architecture/image.md` §Integrity, ADR 0171). |
| `boot_timeout`, `call_timeout`, `pull_timeout` | Optional Go durations. |
| `metrics_address` | Optional host and port, such as `127.0.0.1:9464`, where micad serves `/metrics` over plain HTTP; empty serves none. It has no authentication, so bind it where only the scraper reaches. Pushing metrics and spans over OTLP is set by the unit's `OTEL_METRICS_EXPORTER` and `OTEL_TRACES_EXPORTER` environment, off unless set. What is served is in `docs/architecture/runtime-api.md` §Telemetry. |

A change to the configuration takes a restart. See [upgrade.md](./upgrade.md).

## Install the unit

```
[Unit]
Description=micad node-local microVM runtime
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
ExecStartPre=/usr/bin/mkdir -p /sys/fs/cgroup/mica-supervisors
ExecStart=/opt/mica/micad -config /etc/mica/micad.json
Restart=on-failure
RuntimeDirectory=mica
StateDirectory=mica
StateDirectoryMode=0700
CapabilityBoundingSet=CAP_CHOWN CAP_DAC_OVERRIDE CAP_FOWNER CAP_FSETID CAP_IPC_LOCK CAP_KILL CAP_MKNOD CAP_NET_ADMIN CAP_SETFCAP CAP_SETGID CAP_SETPCAP CAP_SETUID CAP_SYS_ADMIN CAP_SYS_NICE CAP_SYS_PTRACE

[Install]
WantedBy=multi-user.target
```

`systemd-analyze verify` accepted this unit with `ExecStart` naming a binary that exists (run). What the unit relies on:

- **The supervisors must not be in the unit's cgroup.** systemd's default `KillMode=control-group` kills every process left in the unit's cgroup when the unit stops, and a deployment that leaves the supervisors there loses every Machine on each stop of micad (`docs/architecture/adr/0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md` §Consequences). `supervision.cgroup` names a cgroup outside it, and micad opens that directory for each supervisor it starts, so it must exist before micad starts: that is the `ExecStartPre` (`daemon/internal/supervision/supervision.go:53`, read). `/sys/fs/cgroup` is not persistent, so the directory is made at each start. Limits or a delegation the operator sets on that cgroup are written by lines after the `mkdir`, so that each start writes them again: micad makes that cgroup again when a supervisor it starts there is killed by `SIGKILL` before it is ready, keeping only the directory's mode and owner ([recovery.md](./recovery.md) §A supervisors' cgroup made again).
- **`Restart=on-failure`** starts micad again after a crash. The Machines keep running meanwhile ([recovery.md](./recovery.md)).
- **`CapabilityBoundingSet`** is `micad.service`'s: the capabilities micad, its supervisors and each virtiofsd use, and no other (`docs/architecture/runtime.md` §Privileges). A set without one of them fails the calls it allows.
- **`StateDirectory=mica`** is `/var/lib/mica`, the `state_dir` of the example. If it is on another file system than the unit's root, the file system must meet the needs above.

## Offer boot sets

An OS-form Machine boots a boot set by name. A set comes from one of two places:

- **The configuration's `boot_sets`**, as above. A set is a kernel and an initrd by path and digest, and a change needs a restart. The runtime API cannot remove one.
- **The runtime API's Add boot set**, which streams the two files to the node, which keeps them read-only in `boot-sets/` of the state directory. It needs no restart, and Remove boot set refuses a set a Machine's record names (`docs/architecture/adr/0063-a-client-adds-a-boot-set-by-streaming-its-two-files-to-the-node-which-keeps-them-read-only-and-refuses-to-remove-one-a-machine-names.md`; read).

A name a configuration holds is not replaced by an added set: Add boot set under that name with the same digests succeeds and changes nothing, and with other digests is a conflict (`docs/architecture/runtime-api.md` §Boot sets). Start checks both files' digests against the ones recorded, so a file replaced on the host fails the start and not the boot.

## Start it and check it

```
systemctl daemon-reload
systemctl enable --now micad
```

(read) micad does these before it serves a call, in this order: restores the Machines from the state directory and reconciles each against the live supervisors, reconciles the fencing deadline, ends the converter VMs a previous micad left and sweeps the image cache, waiting at most 5 s for all the VMMs that are to end, and only then opens the socket (`daemon/internal/app/app.go:388`). The guests of the Running Machines find their hot-plugged disks again after that. So the socket's existence is the readiness: wait for it.

`micad -check -config <file>` checks the configuration, the digest of each pinned file, the Landlock ABI and `mkfs.ext4` without starting anything (see [upgrade.md](./upgrade.md) §Before you stop micad for what it leaves out). A refused configuration or host ends the process with exit code 1 and one line on standard error, `micad: <reason>`, which the journal holds; a missing `-config` is exit code 2 (`daemon/internal/app/app.go:508`, run on the `memory` Driver). On the `memory` Driver, `SIGTERM` ended the process with exit code 0 and removed the socket (run).

To confirm what the node offers, ask it for runtime info with the Go client of `lib/runtimeapi/`: it lists the Drivers, the kernels, the boot sets with their origins, the capacity and the prefixes. There is no command line client yet ([README.md](./README.md) §What an operator cannot do today).

A second micad started on the same state directory while the first runs fails after one second with `open .../micad.db: timeout` (run): one process holds the database.

## Give its Machines a way out

A Machine reaches nothing but the egress gateway of its host, and what the gateway's table allows it ([ADR 0262](../architecture/adr/0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)). No network policy opens another way. A host needs a gateway for `mica plugin build` of a Feature that downloads, which most do. On a cluster the chart installs one and the node agent writes its table; this section is for a host that runs micad alone.

1. **Build the gateway.** In a checkout of this repository `make sluice` builds the release MICA is pinned to and prints where it is.
2. **Name it in micad's configuration**, at an address outside `ipv4_prefix`, and restart micad, which puts the address on the loopback interface:

   ```json
   "gateway": {"address": "10.77.255.1", "http_port": 3180, "tls_port": 3443, "dns_port": 3053, "tcp_port": 3181, "ports": [3128, 3129]}
   ```

   in `network`. `ports` are its proxy and its listener for model APIs.
3. **Start it** as root with the same ports, in directories that only root reads:

   ```sh
   install -d -m 0700 /run/mica-build /run/mica-build/keys /run/mica-build/state
   sluice --control=/run/mica-build/sluice.sock --keys=/run/mica-build/keys --create-key --state=/run/mica-build/state \
     --proxy-port=3128 --llm-port=3129 --transparent-http-port=3180 --transparent-tls-port=3443 \
     --transparent-dns-port=3053 --transparent-tcp-port=3181
   ```

   It lets nobody out until it is given a table.
4. **Have the build use it**: `mica plugin build ... --egress-control /run/mica-build/sluice.sock --egress-listen 10.77.255.1`. The build gives the gateway its builder VM for as long as the VM lives, and refuses a gateway that serves something else. A build whose `mica` was killed leaves its VM in the table: start the gateway again, which begins with none.

Run in CI: `plugins/release.sh node-start` does steps 2 and 3, and the release's plugins are built through it. A program of your own writes the table with the Go client `github.com/garamsh/sluice/egressapi`.

Do not build on a cluster's node with its micad: the address that micad sends its VMs to is the node's own gateway's, whose table the node agent writes.

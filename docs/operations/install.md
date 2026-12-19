# Installing mvmd on a host

The steps that put mvmd on a host and start it: the host's needs, the packages, or what to place where by hand, the configuration, the unit, and the first start.

On a host that runs naru as a single host, as garam's desktop does, `mvmctl setup single-host` does the steps after the packages in one run: [naru/set-up-a-single-host.md](./naru/set-up-a-single-host.md).

Checked as `README.md` states. A step marked "read" rests on reading the code at that commit and was not run.

## Contents
- The host's needs
- Install the packages
- Keep Machines off the host's LAN
- Place the files
- Write the configuration
- Install the unit
- Offer boot sets
- Start it and check it

## The host's needs

mvmd refuses to start where one of these is missing, and says which.

| Need | Why | Source |
|---|---|---|
| Linux with cgroup v2 mounted at `/sys/fs/cgroup`, and Landlock ABI 6 | The supervisor confines each VMM with them; mvmd refuses to start on a kernel without Landlock ABI 6 | `docs/architecture/runtime.md` §VMM confinement; `daemon/internal/supervisor/landlock.go:65` (read) |
| `/dev/kvm` and `/dev/net/tun` | A VMM needs the first, and a Machine's tap needs the second | `daemon/internal/firecracker/describe.go` `process` (read) |
| `CAP_SYS_ADMIN`, `CAP_SYS_PTRACE` and `CAP_NET_ADMIN` for mvmd | The supervisor's PID namespace, confirming that a namespace has ended, and the taps and the nftables table | `docs/architecture/runtime.md` §Fencing, §Network; `daemon/internal/supervision/supervision.go:77` (read) |
| `net.ipv4.ip_forward` and `net.ipv6.conf.all.forwarding` at 1, for each family the node serves | mvmd writes no sysctl and refuses to start on a served family that reads otherwise; the mvmd package's `/usr/lib/sysctl.d/60-mvmd.conf` sets IPv4's, and IPv6's is the host's | `docs/architecture/runtime.md` §Network (read) |
| The image cache, `images/` of the state directory, on ext4 or f2fs with the `verity` feature, or on btrfs; on a host without, the ext4 in a file that `mvmctl host image-cache` makes | The image cache is guarded by fs-verity, and mvmd refuses to start where it cannot enable it, unless the operator sets `image_store.integrity` to `digest-at-pull` on a kernel without fs-verity (ADR 0171) | `docs/architecture/image.md` §Integrity (read) |
| `disks/`, `snapshots/` and `disk-snapshots/` of the state directory on one file system, with the Machines' run directories | A snapshot is taken in by rename and a disk snapshot by clone | `docs/architecture/runtime.md` §State and stability (read) |
| `mkfs.ext4` | A root disk is formatted with it; mvmd runs it with `-V` at start | `daemon/internal/app/config.go` `DiskConfig` (read) |
| `nft`'s kernel side (nf_tables) | mvmd owns one table, `mvmd`, and changes it by transactions | `docs/architecture/runtime.md` §Network (read) |

mvmd and its supervisors run as root. Whether a narrower set of capabilities than root's would do has not been tried.

## Install the packages

A release carries mvmd and the host daemons as `.deb` and `.rpm` packages for x86_64 ([ADR 0080](../architecture/adr/0080-mvmd-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mvm-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md)), and the same packages for Arch as `.pkg.tar.zst` files ([ADR 0086](../architecture/adr/0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md)). With them, this section replaces Place the files and Install the unit below; Write the configuration still says what each section of the configuration decides. (read: the packages were built, inspected and checked with `systemd-analyze verify` and `systemd-sysusers --dry-run`, and their scripts run with a stand-in `systemctl` as dpkg, rpm and pacman call them, but not installed on a host; no release with packages exists yet.)

| Package | Installs |
|---|---|
| `mvmctl` | `mvmctl`, the slice `mvm.slice` and `mvm-host-check.service`, which runs `mvmctl host check` ([naru/check-a-host.md](./naru/check-a-host.md)) |
| `mvm-guest` | the guest kernel and its `.config`, the Guest Agent's and the converter's initrds, and `guest.json`, under `/usr/lib/mvmd/guest/` |
| `mvmd` | `mvmd`, `/usr/libexec/mvmd/mvmd-supervisor`, `mvmd.service`, the example template `/usr/share/mvmd/mvmd.json.tmpl`, `var-lib-mvmd-images.mount`, which mounts the image cache from `/var/lib/mvmd/images.ext4` where that file exists, and `/usr/lib/sysctl.d/60-mvmd.conf`, which turns IPv4 forwarding on and which the install applies ([ADR 0087](../architecture/adr/0087-a-desktop-hosts-image-cache-is-an-ext4-with-fs-verity-in-a-file-the-mvmd-package-turns-ipv4-forwarding-on-and-the-host-check-names-why-landlock-abi-6-is-missing.md)); it depends on `mvm-vmm-firecracker` |
| `mvm-vmm-firecracker` | Firecracker as its upstream release publishes it, `/usr/lib/mvmd/vmm/firecracker/firecracker`, with `vmm.json` beside it naming its path, SHA-256 and version, and the release's `LICENSE`, `NOTICE` and `THIRD-PARTY` in `/usr/share/doc/mvm-vmm-firecracker/` ([ADR 0090](../architecture/adr/0090-each-vmm-ships-as-an-mvm-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-mvmds-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md)) |
| `mvm-vmm-cloud-hypervisor` | Cloud Hypervisor's static build, `/usr/lib/mvmd/vmm/cloud_hypervisor/cloud-hypervisor`, with its `vmm.json` and the licence texts its licence names in `/usr/share/doc/mvm-vmm-cloud-hypervisor/`; only for a host that runs the `cloud-hypervisor` Driver, and it depends on `mvmd` |
| `mvm-hostd`, `mvm-signer`, `mvm-orchd`, `mvm-proxy` | the daemon and its unit; the last three also their system user. `mvm-hostd` also depends on the distribution's `nftables`: it runs `nft` to apply the host's tables and exits at start without it, so a host without `nft` is not a precondition to check but a package to install |
| `mvmd-node` | not for an mvmd host: the containerd shim `containerd-shim-mvmd-v2`, the shim configurations of the runtime handlers `mvmd-light` and `mvmd-computer`, the containerd 2 drop-in `/etc/containerd/conf.d/20-mvmd.toml` that adds them and the k3s template of the same, for a Kubernetes node that is not Talos ([kubernetes-node.md](./kubernetes-node.md)) |
| `sluice` | not mvmd's: the egress gateway `sluice`, its unit `sluice.service` and its system user `sluice`, from the sluice release mvmd pins, `https://dl.garam.sh/sluice/<sluice tag>/`; `mvm-hostd` depends on it at exactly that version and ships the drop-in that puts it in `mvm.slice` behind the host check ([naru/egress.md](../architecture/naru/egress.md), [ADR 0151](../architecture/adr/0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mvmd-pins-one-sluice-release-by-the-tag-of-its-modules-and-mvm-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)) |

Every package of a release depends on the others it needs at that exact version, so install them from one release; `mvm-hostd` depends on `sluice` at the version the release pins, which `dpkg -I mvm-hostd_<version>_amd64.deb` (or `rpm -qpR`) names under its dependencies, so install that sluice release beside it. The two VMM packages carry the upstream binaries that `tooling/firecracker/fetch.sh` and `tooling/cloud-hypervisor/fetch.sh` pin and verify, under their upstream licence, `Apache-2.0 AND BSD-3-Clause`; the other packages' licence is ADR 0085's.

1. **Fetch the release's files** from the release store, `https://dl.garam.sh/mvmd/<tag>/`, and check them: the signing key against the fingerprint garam.sh publishes, `SHA256SUMS` with that key's signature `SHA256SUMS.asc` (and with cosign's, as Place the files below says), then each file against `SHA256SUMS`. `https://dl.garam.sh/mvmd/index.json` lists the releases: each entry has the `version`, whether it is a `prerelease`, the `commit`, and its `files` with their `name`, `size` and `sha256`. Nothing is installed from GitHub. A release that is not a pre-release is also in the signed apt and dnf repositories at `https://dl.garam.sh/mvmd/apt/` ([ADR 0116](../architecture/adr/0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md)), which hold every such release, so a host installs and upgrades it with its package manager; there is no pacman repository. The key of the repositories is the same `mvmd.asc`, and `https://dl.garam.sh/signing-key.asc` serves it too. Compare its fingerprint with garam.sh's first, then:

   ```
   # apt
   curl -fsSL https://dl.garam.sh/mvmd/apt/mvmd.gpg | sudo tee /usr/share/keyrings/mvmd.gpg >/dev/null
   gpg --show-keys --with-fingerprint /usr/share/keyrings/mvmd.gpg
   curl -fsSL https://dl.garam.sh/mvmd/apt/mvmd.sources | sudo tee /etc/apt/sources.list.d/mvmd.sources >/dev/null
   sudo apt update && sudo apt install mvmd mvm-hostd   # with sluice installed first, as step 2 says
   # dnf; it asks to import the key, whose fingerprint is the one compared
   sudo curl -fsSL -o /etc/yum.repos.d/mvmd.repo https://dl.garam.sh/mvmd/apt/mvmd.repo
   sudo dnf install mvmd mvm-hostd
   ```

   A pre-release is in neither; install it from its files, as the rest of this step and step 2 say. For example, the Debian packages of `v0.1.0`:

   ```
   tag=v0.1.0
   base=https://dl.garam.sh/mvmd/$tag
   mkdir mvmd-$tag && cd mvmd-$tag
   curl -fsSLO "$base/SHA256SUMS" -O "$base/SHA256SUMS.asc" -O "$base/SHA256SUMS.sigstore.json" -O "$base/mvmd.asc"
   gpg --show-keys --with-fingerprint mvmd.asc
   ```

   `mvmd.asc` is the project's signing key ([ADR 0106](../architecture/adr/0106-every-package-file-of-a-release-is-signed-with-the-projects-openpgp-key-an-rpm-signature-in-each-rpm-a-detached-sig-beside-each-arch-package-and-sha256sums-asc-over-the-rest-amending-adr-0080-items-10-and-11.md)). The fingerprint `gpg` prints must be the one garam.sh publishes for it, character for character; if it is not, stop: nothing in the release can then be trusted, whatever its signatures say. Then check `SHA256SUMS` with that key, and cosign's signature as Place the files below says:

   ```
   gpg --import mvmd.asc
   gpg --verify SHA256SUMS.asc SHA256SUMS
   ```

   `gpg` prints `Good signature` from the key whose fingerprint was compared; its warning that the key is not certified with a trusted signature only says no key of the user's own has signed it. `SHA256SUMS` lists every file of the release with its SHA-256, so it vouches for the `.deb` files, which carry no signature of their own, and for the `.rpm` and Arch package files beside their own signatures. Fetch the files the host needs by the names `SHA256SUMS` lists: `grep '\.deb$' SHA256SUMS | cut -c67- | while read -r f; do curl -fsSLO "$base/$f"; done`, and `sha256sum --check --ignore-missing SHA256SUMS`. A pre-release that was published before the key existed has no `SHA256SUMS.asc` or `mvmd.asc`, and the run that published it said so; its files are checked with cosign's signature alone.
2. **Install** what the host runs, from the files of step 1: `mvmd` and `mvm-hostd` and what they depend on (`mvm-vmm-firecracker`, `mvmctl`, `mvm-guest`, and `sluice` from its own release), and `mvm-signer`, `mvm-orchd` or `mvm-proxy` where the host runs them. `apt install ./mvmctl_<version>_amd64.deb ./mvm-guest_<version>_amd64.deb ./mvm-vmm-firecracker_<version>_amd64.deb ./mvmd_<version>_amd64.deb ./sluice_<sluice version>_amd64.deb ...`, or `dnf install ./*.rpm`. On Arch: `pacman -U ./mvmctl-<pkgver>-1-x86_64.pkg.tar.zst ./mvm-guest-<pkgver>-1-x86_64.pkg.tar.zst ./mvm-vmm-firecracker-<pkgver>-1-x86_64.pkg.tar.zst ./mvmd-<pkgver>-1-x86_64.pkg.tar.zst ./sluice-<sluice pkgver>-1-x86_64.pkg.tar.zst ...`, where `<pkgver>` is the tag without `v` and with the pre-release's `-` dropped (`v0.1.0-rc.1` is `0.1.0rc.1`). Each package file carries a signature by the key of step 1, which the package manager checks once the host trusts the key: on an rpm host, `rpm --import mvmd.asc` once, then `rpm -K ./*.rpm` reports `digests signatures OK` for each file before `dnf install`; on Arch, fetch each package's `<file>.pkg.tar.zst.sig` beside it (`SHA256SUMS` lists them), add the key to pacman's keyring and sign it locally once, `pacman-key --add mvmd.asc` and `pacman-key --lsign-key <fingerprint>` with the fingerprint compared in step 1, and `pacman -U` then checks each file's `.sig` and refuses one that is not the key's. A `.deb` is checked through `SHA256SUMS`, as step 1 does. Installing starts nothing and enables nothing.
3. **The VMM came with mvmd.** `mvm-vmm-firecracker` installed Firecracker, and the example template names it as `{{json .vmm.firecracker.path}}` and `{{json .vmm.firecracker.sha256}}`, which its `vmm.json` fills (read: rendered by `mvmctl gen mvmd-config` over a manifest of that form and parsed by mvmd in the tests, not on a host). For Cloud Hypervisor, install `mvm-vmm-cloud-hypervisor` too, and in the template set `"driver": "cloud-hypervisor"` and replace the `firecracker` section with a `cloud_hypervisor` section of the same fields whose binary is `{{json .vmm.cloud_hypervisor.path}}` and digest `{{json .vmm.cloud_hypervisor.sha256}}`.
4. **Write mvmd's template.** Copy `/usr/share/mvmd/mvmd.json.tmpl` to `/etc/mvmd/mvmd.json.tmpl` and set the network and the rest as Write the configuration below says. Leave the `{{json ...}}` actions: at each start of `mvmd.service`, `mvmctl gen mvmd-config` executes the template over `/usr/lib/mvmd/guest/guest.json`, with the key `vmm` holding each `/usr/lib/mvmd/vmm/<key>/vmm.json` by its directory's name, and writes `/run/mvmd/config.json`, so the guest kernel's and initrds' paths and digests are always those of the installed `mvm-guest`, and the VMM's those of the installed VMM package. A key the manifests lack, such as `.vmm.cloud_hypervisor` on a host without its package, a VMM directory without a readable `vmm.json`, or a result that is not JSON, fails the start with the reason in the journal. The template keeps the supervisors in `/sys/fs/cgroup/mvmd-supervisors` and the VMMs in `/sys/fs/cgroup/mvmd-vmm`, top-level cgroups outside every unit, which is what keeps Machines running across a restart of mvmd; change them only to other paths outside every unit.
5. **Write each daemon's flags** in `/etc/mvmd/<unit>.env`: `MVM_HOSTD_ARGS=...` in `mvm-hostd.env`, `MVM_SIGNER_ARGS`, `MVM_ORCHD_ARGS`, and `MVM_PROXY_ARGS` in theirs, and the gateway's `SLUICE_ARGS` in `/etc/sluice/sluice.env`. The proxy's flags, and how a renewed zone certificate reaches it without a restart, are in [proxy-hosts.md](./proxy-hosts.md). The units run `mvm-hostd $MVM_HOSTD_ARGS`, `mvm-signer serve $MVM_SIGNER_ARGS`, and so on. The signer keeps its state in `/var/lib/mvm-signer` and orch in `/var/lib/mvm-orchd`, as the users `mvm-signer` and `mvm-orchd`; `mvm-proxy` runs as `mvm-proxy`, whose user and group must be 6003, the group hostd writes the routing file for. `sluice` runs as `sluice`, whose ID the host picks and hostd looks up at its start, with no capability, serves its control socket at `/run/sluice/control.sock`, which only root reaches, and keeps each Machine's CA in `/var/lib/sluice`, which only it reads; it needs no flag. The install fails, naming the IDs, when the host already has a `mvm-proxy` with another. `MVM_HOSTD_ARGS` gives `--machine-gateway`, mvmd's `network.ipv4_gateway`, where the gateway listens: hostd without it refuses every Machine on no network (501), since such a Machine leaves only through the gateway ([naru/host.md](../architecture/naru/host.md) §The egress gateway). hostd keeps the gateway's workspaces in `/var/lib/mvm-hostd/egress.json` (`--egress-state`). Its gateway keys, which a secret is sealed to, are in `/var/lib/sluice/keys` (`--keys`). How the operator places one and a caller then gives its Machines secrets through the gateway is [egress-gateway.md](./egress-gateway.md).
6. **Give the image cache fs-verity** where the host's file system has none, such as a desktop's ext4: `mvmctl host image-cache`. It makes `/var/lib/mvmd/images.ext4`, a sparse 64 GiB ext4 with the `verity` feature (`--size-gib` for another size), and mounts it at `/var/lib/mvmd/images` with `var-lib-mvmd-images.mount`, which mounts it again at every boot before mvmd and the host check run. On a host whose file system takes fs-verity it does nothing. (read: run here with stand-ins for `mkfs.ext4` and `systemctl` only.)
7. **Check the host and start the units:**

   ```
   systemctl start mvm-host-check
   systemctl status mvm-host-check
   systemctl enable --now mvmd mvm-hostd
   ```

   `mvm-hostd.service` wants `sluice.service`, so starting hostd starts the egress gateway; `systemctl is-active sluice` prints `active` once it runs. Each daemon's unit requires `mvm-host-check.service`, so a host that misses a condition starts none of them, and `journalctl -u mvm-host-check` holds the check's lines. The check reads mvmd's state directory at `/var/lib/mvmd`; a host whose template names another adds a drop-in that runs `mvmctl host check --state-dir <dir>`.

Then check it as Start it and check it below says. Hosts that make up a new cluster, each running the signer and orch beside mvmd and hostd, are provisioned as [cluster-input.md](./cluster-input.md) says and bootstrapped as [new-cluster.md](./new-cluster.md) says, which write each daemon's flags with `mvmctl gen cluster-host`.

## Keep Machines off the host's LAN

A host that serves other people's Machines keeps them off its LAN with its own firewall ([ADR 0088](../architecture/adr/0088-a-host-forbids-every-machine-its-lan-prefixes-and-a-direct-egress-exception-never-reaches-one-amending-adr-0081-item-2.md)). Its egress interface stays on the host's existing network, with no bridge or VLAN of its own (the decision on #866), so what keeps a Machine off the LAN is the rule on its destination:

- In `MVM_HOSTD_ARGS`, give `--management-prefix` (hostd writes the table `inet naru` only with it, and refuses `--forbidden-prefix` without it) and `--forbidden-prefix` once for every prefix of the LAN: its IPv4 prefix, such as `--forbidden-prefix=192.168.0.0/24`, and every IPv6 prefix it has, the ULA and the global one alike. Each must be masked; hostd refuses to start on `192.168.0.1/24` and names `192.168.0.0/24`.
- A Machine's traffic to the internet still leaves through the LAN's router as its next hop. A destination inside a forbidden prefix, the router's own address included, is dropped and counted by the rule `a Machine to a forbidden prefix`, whatever the Machine's egress policy admits, and the egress gateway refuses a name that resolves into one.
- A create or a resume whose egress rule overlaps a forbidden prefix, `0.0.0.0/0` and `::/0` included, is refused `egress-forbidden`, by the host API and by the Machine API. A Machine that needs the internet directly names the internet's prefixes without the LAN's, or reaches its hosts through the gateway.
- Under orch, give each member `--forbidden-prefix` too, every prefix any host of the cluster forbids, so the Machine API refuses such a create before it reaches a host.

(read) To check: `GET /v1/host` answers the list as `forbiddenPrefixes`, and `nft list chain inet naru forward` shows the rule `a Machine to a forbidden prefix` with its counter, which rises when a Machine tries an address of the LAN.

## Limit each Machine's egress

A host's Machines leave through its public address, so its firewall holds each one to no mail port, a rate and a number of open connections ([ADR 0105](../architecture/adr/0105-a-host-holds-each-machines-egress-to-no-mail-port-a-rate-and-a-number-of-open-connections-in-its-table-inet-naru-and-keeps-what-a-create-asked-for-as-an-mvmd-annotation.md)). They take effect with `--management-prefix`, as the rest of `inet naru` does.

- The defaults hold a Machine to 20 Mbit/s and 256 connections at once, and let no create ask for more. To change what a Machine whose spec asks for nothing gets, give `--machine-bandwidth` and `--machine-connections`; to let a spec's `egressLimits` ask for more, raise `--machine-bandwidth-max` and `--machine-connections-max`. A default above its most is refused at start.
- hostd writes a journal line `egress connection` for each finished connection of a Machine (`journalctl -u mvm-hostd`), and stops a Machine that sends more than 50 packets to a mail port, or tries more than 1000 new connections past its number, in 10 minutes, logging `egress limit stop`. To change them, give `--egress-stop-mail-tries`, `--egress-stop-connection-tries` and `--egress-window`; the stops are kept in `--egress-stops-state` (default `/var/lib/mvm-hostd/egress-stops.json`).
- TCP 25, 465 and 587 are dropped for every Machine and for the egress gateway, and no flag opens them.

(read) To check: `GET /v1/host` answers the limits as `machineLimits`, and `nft list chain inet naru machine_limits` shows the rules `a Machine to a mail port`, `a Machine over its connections` and `a Machine over its bandwidth` with their counters.

## Place the files

Without the packages, build the two binaries from `daemon/` with the Go toolchain `go.work` names, or take them from a release. Run:

```
cd daemon
go build -o /opt/mvmd/mvmd ./cmd/mvmd
go build -o /opt/mvmd/mvmd-supervisor ./cmd/mvmd-supervisor
```

(read; no release exists until the first tag is pushed, and the workflow has not run) A release of mvmd (tagged `v*`; a tag with a `-` is a pre-release), published at `https://dl.garam.sh/mvmd/<tag>/` as step 1 of Install the packages says, carries `mvmd`, `mvmd-supervisor`, the Guest Agent's initrd and the converter's initrd for linux/amd64, named `<name>-<tag>-linux-amd64`, with `SHA256SUMS`, its signature by the project's key `SHA256SUMS.asc`, the key `mvmd.asc` and cosign's signature `SHA256SUMS.sigstore.json`. Compare the key's fingerprint with garam.sh's as step 1 of Install the packages says, then verify the signatures and the files before placing them:

```
gpg --verify SHA256SUMS.asc SHA256SUMS
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/garamsh/mvmd/.github/workflows/release.yml@refs/tags/<tag>" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
sha256sum --check SHA256SUMS
```

Outside its packages, the release carries no kernel, VMM binary or boot set: those stay the files the configuration pins. `.github/workflows/release.yml` makes the release and puts it in the release store, and `make release VERSION=<tag>` builds its assets.

Place beside them, each at an absolute path of its own, the files the configuration pins: the VMM binary (Firecracker or Cloud Hypervisor), the guest kernel and initrd, the converter's kernel and initrd, and the kernel and initrd of each boot set. Take each file's digest with `sha256sum`; the configuration names it, mvmd checks it at start, and the supervisor checks it before every boot.

The state directory is created if it is absent, mode 0700 (`daemon/internal/boltstore/boltstore.go:36`). The socket's directory must exist.

## Write the configuration

The configuration is one JSON file, `mvmd -config <file>`. A field mvmd does not know is an error, so a misspelling is not ignored (`daemon/internal/app/config.go` `ParseConfig`, run). This example is for Firecracker, with its digests made up; mvmd's parser accepted it as written:

```json
{
  "socket": {"path": "/run/mvmd/mvmd.sock", "mode": "0660", "group": "mvmd-clients"},
  "state_dir": "/var/lib/mvmd",
  "driver": "firecracker",
  "vmm_uid_range": {"first": 100000, "count": 4096},
  "firecracker": {
    "binary": "/opt/mvmd/firecracker",
    "binary_sha256": "1111111111111111111111111111111111111111111111111111111111111111",
    "kernels": {"default": {"path": "/opt/mvmd/vmlinux", "sha256": "2222222222222222222222222222222222222222222222222222222222222222"}},
    "default_kernel": "default",
    "initrd": "/opt/mvmd/guest-agent-initrd.cpio",
    "initrd_sha256": "3333333333333333333333333333333333333333333333333333333333333333",
    "boot_sets": {
      "os": {
        "kernel": {"path": "/opt/mvmd/os-vmlinux", "sha256": "4444444444444444444444444444444444444444444444444444444444444444"},
        "initrd": {"path": "/opt/mvmd/os-initrd.cpio", "sha256": "5555555555555555555555555555555555555555555555555555555555555555"}
      }
    }
  },
  "conversion": {
    "kernel": "/opt/mvmd/converter-vmlinux",
    "kernel_sha256": "6666666666666666666666666666666666666666666666666666666666666666",
    "initrd": "/opt/mvmd/converter-initrd.cpio",
    "initrd_sha256": "7777777777777777777777777777777777777777777777777777777777777777",
    "converter": "mvmd-converter-1",
    "vcpus": 2,
    "memory_bytes": 2147483648,
    "output_bytes": 8589934592,
    "name_set_bytes": 67108864,
    "limit": "10m"
  },
  "disk": {"mkfs": "/usr/sbin/mkfs.ext4"},
  "supervision": {
    "binary": "/opt/mvmd/mvmd-supervisor",
    "cgroup": "/sys/fs/cgroup/mvmd-supervisors",
    "vmm_cgroup": "/sys/fs/cgroup/mvmd-vmm"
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
| `socket` | The socket's file permissions are the only authentication, so `mode` and `group` name who may call mvmd. The group must exist. The path is bound as written, and a path over 107 bytes fails to bind with `invalid argument` (run). |
| `state_dir` | Absolute. Holds `mvmd.db` and the directories in [README.md](./README.md) §What mvmd keeps. |
| `driver` | `firecracker`, `cloud-hypervisor` or `memory`. A real Driver needs the `supervision`, `conversion`, `disk` and `network` sections, and the `memory` Driver refuses the `disk`, `conversion` and `registry` sections; the `memory` Driver runs no VMM and is for development (`daemon/internal/app/config.go` `check`, read). |
| `vmm_uid_range` | The UIDs and GIDs mvmd gives to Machines and to converters, one each. The first is not zero, and the count bounds the Machines the node holds. Choose a range no account of the host uses. |
| `firecracker` or `cloud_hypervisor` | The pinned binary, kernels by name, the default kernel, the guest initrd, and boot sets by name. At least one kernel; the default is one of them. |
| `conversion` | The converter's kernel and initrd, its size and its time limit. There is no default: a converter too small for an image fails the pull. |
| `supervision` | `binary` is the supervisor. `cgroup` must exist when it is set, and puts each supervisor outside mvmd's cgroup, which the unit below relies on. `vmm_cgroup` is made by mvmd. |
| `network` | The prefixes the node serves (IPv4, IPv6 or both), the gateway, and the resolvers. A real Driver requires it. |
| `host_directory` | Optional, and only with the `cloud-hypervisor` driver: `root`, an absolute clean path other than `/`, below which a Machine may be given one directory of the host, and `virtiofsd`, the absolute path of the host's `virtiofsd` (the distribution's package; `/usr/lib/virtiofsd` or `/usr/libexec/virtiofsd`). Without it a create that names a host directory is refused. The guest kernel needs `CONFIG_FUSE_FS` and `CONFIG_VIRTIO_FS`, which the packaged one has ([ADR 0110](../architecture/adr/0110-a-machine-on-a-single-host-has-one-host-directory-attached-through-a-virtiofsd-of-its-own-that-sees-only-that-directory.md)). |
| `layers` | Optional: `directory`, an absolute clean path on the state directory's file system, where the plugin layer of the digest `sha256:<hex>` is the file `<hex>`, readable by all and writable by its owner alone ([ADR 0180](../architecture/adr/0180-a-plugin-layer-is-a-read-only-file-named-by-its-digest-that-many-machines-attach-and-the-runtime-api-applies-plugins-and-starts-with-hardware-amending-adr-0009.md)). The node agent's plugin cache is such a directory. Without it the layer calls and Apply plugins are refused. |
| `registry` | Optional: a credentials file, credential helpers and a CA bundle. They are read at each pull, so a change reaches the next pull without a restart (`docs/architecture/runtime.md` §Registry access). |
| `image_store` | Optional, and only with a real driver: `integrity`, `fs-verity` (the default) or `digest-at-pull`, and `rehash_on_boot`, a boolean for `digest-at-pull` only. `digest-at-pull` is for a node whose kernel has no fs-verity: a pull records the image file's SHA-256 with its mode, owner, size and modification time, and each boot checks them, or with `rehash_on_boot` the whole file. No read is checked after that, so a block changed on disk, by a disk fault or by anyone with root on the host, reaches the guest unnoticed, and root can restore a modification time; mvmd logs a warning at every start. An image pulled under the other mode is refused at boot until it is removed and pulled again (`docs/architecture/image.md` §Integrity, ADR 0171). |
| `boot_timeout`, `call_timeout`, `pull_timeout` | Optional Go durations. |
| `metrics_address` | Optional host and port, such as `127.0.0.1:9464`, where mvmd serves `/metrics` over plain HTTP; empty serves none. It has no authentication, so bind it where only the scraper reaches. Pushing metrics and spans over OTLP is set by the unit's `OTEL_METRICS_EXPORTER` and `OTEL_TRACES_EXPORTER` environment, off unless set. What is served is in `docs/architecture/runtime-api.md` §Telemetry. |

A change to the configuration takes a restart. See [upgrade.md](./upgrade.md).

## Install the unit

```
[Unit]
Description=mvmd node-local microVM runtime
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
ExecStartPre=/usr/bin/mkdir -p /sys/fs/cgroup/mvmd-supervisors
ExecStart=/opt/mvmd/mvmd -config /etc/mvmd/mvmd.json
Restart=on-failure
RuntimeDirectory=mvmd
StateDirectory=mvmd
StateDirectoryMode=0700

[Install]
WantedBy=multi-user.target
```

`systemd-analyze verify` accepted this unit with `ExecStart` naming a binary that exists (run). What the unit relies on:

- **The supervisors must not be in the unit's cgroup.** systemd's default `KillMode=control-group` kills every process left in the unit's cgroup when the unit stops, and a deployment that leaves the supervisors there loses every Machine on each stop of mvmd (`docs/architecture/adr/0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md` §Consequences). `supervision.cgroup` names a cgroup outside it, and mvmd opens that directory for each supervisor it starts, so it must exist before mvmd starts: that is the `ExecStartPre` (`daemon/internal/supervision/supervision.go:53`, read). `/sys/fs/cgroup` is not persistent, so the directory is made at each start. Limits or a delegation the operator sets on that cgroup are written by lines after the `mkdir`, so that each start writes them again: mvmd makes that cgroup again when a supervisor it starts there is killed by `SIGKILL` before it is ready, keeping only the directory's mode and owner ([recovery.md](./recovery.md) §A supervisors' cgroup made again).
- **`Restart=on-failure`** starts mvmd again after a crash. The Machines keep running meanwhile ([recovery.md](./recovery.md)).
- **`StateDirectory=mvmd`** is `/var/lib/mvmd`, the `state_dir` of the example. If it is on another file system than the unit's root, the file system must meet the needs above.

## Offer boot sets

An OS-form Machine boots a boot set by name. A set comes from one of two places:

- **The configuration's `boot_sets`**, as above. A set is a kernel and an initrd by path and digest, and a change needs a restart. The runtime API cannot remove one.
- **The runtime API's Add boot set**, which streams the two files to the node, which keeps them read-only in `boot-sets/` of the state directory. It needs no restart, and Remove boot set refuses a set a Machine's record names (`docs/architecture/adr/0063-a-client-adds-a-boot-set-by-streaming-its-two-files-to-the-node-which-keeps-them-read-only-and-refuses-to-remove-one-a-machine-names.md`; read).

A name a configuration holds is not replaced by an added set: Add boot set under that name with the same digests succeeds and changes nothing, and with other digests is a conflict (`docs/architecture/runtime-api.md` §Boot sets). Start checks both files' digests against the ones recorded, so a file replaced on the host fails the start and not the boot.

## Start it and check it

```
systemctl daemon-reload
systemctl enable --now mvmd
```

(read) mvmd does these before it serves a call, in this order: ends the converter VMs a previous mvmd left, sweeps the image cache, restores the Machines from the state directory and reconciles each against the live supervisors, then reconciles the fencing deadline, and only then opens the socket (`daemon/internal/app/app.go:267`). So the socket's existence is the readiness: wait for it.

`mvmd -check -config <file>` checks the configuration, the digest of each pinned file, the Landlock ABI and `mkfs.ext4` without starting anything (see [upgrade.md](./upgrade.md) §Before you stop mvmd for what it leaves out). A refused configuration or host ends the process with exit code 1 and one line on standard error, `mvmd: <reason>`, which the journal holds; a missing `-config` is exit code 2 (`daemon/internal/app/app.go:338`, run on the `memory` Driver). On the `memory` Driver, `SIGTERM` ended the process with exit code 0 and removed the socket (run).

To confirm what the node offers, ask it for runtime info with the Go client of `lib/runtimeapi/`: it lists the Drivers, the kernels, the boot sets with their origins, the capacity and the prefixes. There is no command line client yet ([README.md](./README.md) §What an operator cannot do today).

A second mvmd started on the same state directory while the first runs fails after one second with `open .../mvmd.db: timeout` (run): one process holds the database.

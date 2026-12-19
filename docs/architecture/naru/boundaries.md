# Boundaries

> PR #1250 removed orch, the signer, the proxy, `mvm-hostd`, the host mesh and the Machine API with the old cluster (garamsh/mvmd#1148). What this document says of them describes the code before that PR, which its links to removed documents point at; #867 removes what remains of the Node image and init.

What naru owns, what it leaves to mvmd, and the obligations mvmd's deployment puts on it.

The words Node, host, microVM and Machine are those of the [glossary](./glossary.md): a host is a Linux system that runs naru's daemons and serves microVMs, a Node is a system naru's init boots, the form [ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md) retires, and Machine is mvmd's word for a microVM. Claims about garamsh/mvmd hold at the commit the Go modules pin for mvmd's `lib/runtimeapi`, `b0a6fbe45116301a1a39af97006c7d4a33d8849f` ([ADR 0101](./adr/0101-the-mvmd-the-image-carries-is-the-commit-the-go-modules-pin-and-a-machine-that-does-not-hold-the-requested-address-is-refused.md): the image builds that commit, so the daemon and hostd's client are one version; the PM moved the pin to `b1a60cd649673a6db5fa72ca8cc23f088fd83639` for aurora#811 for aurora#811 from `191326aca748a0e6e365578016ab87455107164e`, which it had for garamsh/naru#110; they were read at `d189133bba8d842d2bcb20046f39fe03161efeb1` and not read again at the new commit); they promise nothing about later versions. The mvmd claims were read again at `d189133bba8d842d2bcb20046f39fe03161efeb1` when it replaced `f08e9130c57c0d71e2bb21ac1deb048563ec3ef8`: the table's mvmd ADRs 0003, 0008, 0011, 0012, 0015 and 0021 have no change between the two commits (`git diff --stat` over them is empty), and `runtime.md` §Fencing, §State and stability and §Network and `guest.md` §Kernel conditions were read at the new commit, where §Network gains the `network.no_masquerade` and runtime-info bullets and an exception for the first in the Enforcement bullet.

## Current decisions

### What naru owns

- **naru owns a service on a host, not the Node** ([ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md)). It owns `mvm-hostd`, `mvm-signer`, `mvm-orchd`, `mvm-proxy` and `mvmctl`, the packages and systemd units that install and run them with mvmd ([ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)), the guest kernel and initrds, and the check that a host meets the kernel conditions ([ADR 0143](./adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md)).
- **The operator owns the host:** a distribution of ADR 0143's list, its kernel and boot, the disks and file systems (mvmd's state directory within ADR 0143's conditions), the network, time, users, login and hardening. naru configures none of them.
- **There is no Node API** ([ADR 0145](./adr/0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md)). A host's services, logs and time are systemd's, an upgrade is the package manager's, and a daemon reads its own configuration files. The host API is internal to one release; the Machine API is the public way in ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md)).
- **naru runs no cluster on its hosts** ([ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md)). What places Machines across hosts is orch ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md)).
- **Every authority is a signer's** ([ADR 0125](./adr/0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md), [signer.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/signer.md)). hostd serves the pair the signer issues and trusts the signer's authorities; no daemon issues certificates of its own.
- **A host is given its registry credentials and trust** ([ADR 0026](./adr/0026-a-node-takes-registry-credentials-and-trust-as-configuration-an-ecr-credential-comes-from-iam-roles-anywhere-and-an-agent-pair-without-the-required-organization-is-set-aside.md), [mvmd ADR 0100](../adr/0100-a-node-takes-a-registry-credential-only-from-its-configuration-or-a-named-helper-and-runs-no-cloud-specific-credential-service.md)): a CA and a credential per registry, a username and password or the name of a `docker-credential-<name>` helper, and no vendor's credential service. The files or flags that carry them on a package host are decided by garamsh/mvmd#863.
- **Until garamsh/mvmd#867 deletes them, the node OS parts stay in the tree.** Init, the Node API, the image, the installer and the Node layout keep working on an image host as [init.md](./init.md), [image.md](./image.md) and [config.md](./config.md) describe them; nothing new is built on them.
- **No orchestrator logic runs on a host outside orch and hostd.**

### With mvmd

- **naru packages mvmd and runs it as a systemd unit** ([ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)). mvmd keeps no kernel configuration or patches.
- **naru builds the guest kernel; the host kernel is the distribution's,** checked against the conditions of [ADR 0143](./adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md) by `mvmctl host check`, which a package host runs before its daemons start ([ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md) item 4, [config.md](./config.md) §Operator tooling: mvmctl).
- **mvmd's deployment constraints are obligations on naru.** Each row below is one a reviewer looks for in naru's packages, units and host check, with its source in mvmd's `docs/architecture/`. A kernel row is a condition of the host that the check reads, not a line of a kernel naru builds.

| Obligation | mvmd source |
|---|---|
| Every `mvmd-supervisor` process runs outside mvmd's cgroup. | ADR 0003; `runtime.md` §Fencing |
| mvmd and the supervisor hold the capabilities, limits and kernel features that ADR 0003 (Consequences and Errata), ADR 0015 and ADR 0012 list. | ADR 0003; ADR 0015; ADR 0012 |
| The host's kernel has nf_tables with the netdev and inet families, connection tracking and NAT. | ADR 0012 |
| No other tool flushes the whole nftables ruleset or edits mvmd's two `mvmd` tables. | ADR 0012 |
| IP forwarding is on per family the host serves; mvmd's configuration gives a prefix per family, an IPv4 gateway if IPv4 is served, and resolvers. The mvmd package turns IPv4's on. | ADR 0011; ADR 0087 |
| mvmd's image cache, `images/` of its state directory, is on a file system with fs-verity (ext4 with `verity`, f2fs with it, btrfs): the host's own, or the ext4 in a file `mvmctl host image-cache` makes. | ADR 0008; ADR 0087 |
| `snapshots/` shares a file system with the Machines' run directories, and root disks stay files in `disks/` of the state directory. | `runtime.md` §State and stability; ADR 0021 |
| The guest kernel meets mvmd's built-in conditions. | `guest.md` §Current decisions |

- **What Machines across hosts ask of mvmd (decided, not built).** A stream read of a disk no running Machine holds, or of a disk snapshot, and a Create disk from a stream with its size and SHA-256 ([ADR 0109](./adr/0109-each-host-is-authoritative-for-what-runs-on-it-and-keeps-running-it-without-orch-orch-keeps-desired-state-placement-and-routes-and-a-machine-is-rebound-only-on-its-old-hosts-acknowledgement-or-abandonment.md) item 8), for the first goal; and, for the GPU goal, device attach in Create Machine with Snapshot refused while a device is attached, the Cloud Hypervisor Driver's VFIO devices, vCPU affinity, hugepages and NUMA with a capability `device-passthrough`, and the device inventory in runtime information ([ADR 0111](./adr/0111-a-gpu-machine-runs-on-the-cloud-hypervisor-driver-with-whole-devices-by-vfio-on-a-bare-metal-host-pinned-to-the-devices-numa-node-with-hugepages.md) item 10). Each is an addition to `v1alpha2` and an issue in garamsh/mvmd.

## Rationale

- [ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md): why naru is a service on a general Linux host and no longer owns the Node, and which ADRs that supersedes.
- [ADR 0143](./adr/0143-a-host-runs-naru-when-its-kernel-meets-a-checked-list-of-conditions-and-the-first-distributions-are-debian-13-ubuntu-fedora-and-the-rhel-10-family.md): the kernel conditions, why vhost-vsock is not one, and the first distributions.
- [ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md): why signed packages and systemd units, and what an upgrade gives up.
- [ADR 0145](./adr/0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md): why the host API is internal to one release and the Node API ends with init.
- [ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md): why naru runs no cluster on its hosts.
- [ADR 0003](./adr/0003-naru-deploys-and-supervises-mvmd-builds-both-kernels-and-carries-mvmds-deployment-constraints.md): the full text of each obligation with the mvmd passage it was read from.

## Open questions

- **How a host joins without init.** `lib/layout` is rewritten around the daemons' files, and the join that init finished is redone, in garamsh/mvmd#867. Where a daemon's configuration lives on a package host, and how each obligation above is met by a unit, are [mvmd ADR 0080](../adr/0080-mvmd-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mvm-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) items 3, 5 and 7.
- **How an operator reaches the signer from off its host** without the Node API's forward (ADR 0145 item 5).
- **The minimum hardening baseline** naru documents for the operator's host (ADR 0142 Consequences).

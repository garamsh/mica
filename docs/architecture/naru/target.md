# Target

> PR #1250 removed orch, the signer, the proxy, `mvm-hostd`, the host mesh and the Machine API with the old cluster (garamsh/mvmd#1148). What this document says of them describes the code before that PR, which its links to removed documents point at; #867 removes what remains of the Node image and init.

Where each of the eight concepts of a Node operating system, naru's target until 2026-12-11, goes now that naru is a service on a general Linux host.

The concepts are those of the Talos Linux Node operating system, cited by concept and not copied; goal garamsh/naru#44 decided the eight (decision 1). The Node here is the glossary's ([glossary.md](./glossary.md)).

## Current decisions

- **A Node operating system is no longer naru's target** ([ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md)). naru is a set of daemons on a host the operator installs and keeps, and each concept is either the distribution's, a daemon's, or gone.
- **The built concepts stay in the tree until garamsh/mvmd#867 deletes them.** Their responsibility documents ([init.md](./init.md), [image.md](./image.md), [config.md](./config.md)) describe that code; nothing new is built on it.
- **A new cluster of package hosts is bootstrapped without init** ([ADR 0091](../adr/0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md)). Every member runs the signer, a member of orch and `mvm-hostd` with the flags `mvmctl gen cluster-host` renders from one cluster file; the first member's signer is initialised and the others join it, orch is one static cluster of the members, each `mvm-hostd` serves its own signer's pair and enrolls and is admitted, and root reaches a signer through its socket forwarded over SSH ([docs/operations/new-cluster.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/operations/new-cluster.md)).
- **No orchestrator logic runs outside orch and hostd** ([ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md)).

## The eight concepts

| Concept | Was decided in | Now |
|---|---|---|
| 1. Node API | [ADR 0017](./adr/0017-the-node-api-is-served-by-init-over-mutual-tls-from-its-own-authority-and-naructl-is-its-client.md) | ends with init ([ADR 0145](./adr/0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md)): systemd and the package manager do its calls |
| 2. Configuration model | [ADR 0018](./adr/0018-a-nodes-configuration-is-a-base-and-numbered-revisions-stored-on-the-data-disk-and-changed-by-merge-patch.md) | each daemon's own configuration files (garamsh/mvmd#863) |
| Reboot, the step three others needed | [ADR 0022](./adr/0022-a-node-is-rebooted-through-the-node-api-by-post-v1-reboot-or-the-reboot-apply-mode-and-init-answers-before-it-stops.md) | the operator's |
| 3. Reset, wipe and recovery | [ADR 0082](./adr/0082-a-host-resets-its-store-its-data-disk-or-both-through-post-v1-reset-at-its-next-boot-and-a-refused-host-serves-maintenance-mode-to-operators-under-orchs-host-ca.md), [ADR 0129](./adr/0129-a-reset-of-scope-data-keeps-the-hosts-identity-the-system-extensions-and-the-stored-configuration-and-a-signer-host-is-reset-only-of-its-data-with-a-restore-for-it-superseding-adr-0082-in-part.md) | the operator's, by stopping the units and removing their state |
| 4. A/B image upgrade with automatic rollback | [ADR 0020](./adr/0020-a-node-boots-one-kernel-file-per-slot-of-the-esp-with-the-initramfs-embedded-and-a-trial-slot-is-reached-once-by-bootnext.md), [ADR 0025](./adr/0025-an-upgrade-is-a-bundle-posted-to-v1-upgrade-which-init-writes-to-the-trial-slot-and-the-trial-boot-promotes-when-healthy-and-rolls-back-when-not.md) | a package upgrade, with no automatic rollback ([ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)) |
| 5. System extensions | [ADR 0055](./adr/0055-orch-and-the-signer-are-delivered-as-a-system-extension-a-squashfs-image-init-mounts-read-only.md) | packages ([ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)) |
| 6. Dynamic Node join | [ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md) | removed with the cluster; a package host enrolls with orch and is admitted by its pairing code, and a new cluster's members are bootstrapped from one cluster file ([ADR 0091](../adr/0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md)) |
| 7. Discovery and membership | none | not pursued: orch keeps the hosts and the mesh ([orch.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/orch.md)) |
| 8. Control-plane HA | [ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md) | removed with the cluster |

## Rationale

- [ADR 0142](./adr/0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md): why naru stops being a Node operating system.
- [ADR 0091](../adr/0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md): how a new cluster of package hosts is bootstrapped and joined without init.
- [ADR 0144](./adr/0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md) and [ADR 0145](./adr/0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md): what takes the upgrade, the extensions and the Node API's calls.

## Open questions

None.

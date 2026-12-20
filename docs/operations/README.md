# Operations

What an operator does to install mvmd on a host or a Kubernetes cluster, upgrade it while Machines run, and recover it after a failure.

Checked against commit 01ddc72743a984b10756284d9e848e08bef6f4b9 of garamsh/mvmd, by reading the code and the architecture documents it cites. The configuration example was run through mvmd's own parser, the unit file through `systemd-analyze verify`, and `mvmd` was built and started on the memory Driver. Nothing here was run against a real VMM, a real nftables table or a real cgroup tree; a step that rests on reading alone says so. A claim holds for that commit and promises nothing about later ones.

## Documents

| File | Covers |
|---|---|
| [install.md](./install.md) | The packages, or what to place where by hand, the configuration, the unit and its permissions, boot sets, the first start |
| [upgrade.md](./upgrade.md) | Replacing mvmd while Machines run: what survives a restart, the order, a package upgrade, a rollback |
| [recovery.md](./recovery.md) | After an mvmd crash, after a host reboot, and when the state directory is damaged or lost |
| [kubernetes-node.md](./kubernetes-node.md) | A Kubernetes node of the operator's cluster: its requirements, the shim and its runtime handlers on Talos and on Debian 13 with kubeadm or k3s, and the `mvmd.garam.sh/NodeReady` condition the node agent writes |
| [cluster-install.md](./cluster-install.md) | Installing mvmd's install bundle on the operator's Kubernetes cluster: the release's bundle and its checks, what it needs first, the Secrets the operator makes, the chart's values, the signing policy, connecting to garam, and the plain manifests |
| [cluster-keys.md](./cluster-keys.md) | The keys of models and APIs on a cluster: the gateway's key, registering a route, replacing and removing a key, and a Secret kept by External Secrets |
| [cluster-upgrade.md](./cluster-upgrade.md) | Upgrading mvmd on a cluster: the order and the window, `mvmctl cluster upgrade-check`, the chart, each node's shim, `suspend-node` and `resume-node` around a reboot, and going back |
| [display.md](./display.md) | A workspace with a screen: the `display` plugin's services, building it, and a template that prebakes it, reached through the node API's port proxy |
| [bench.md](./bench.md) | Measuring a Sandbox's latency with `mvm-bench`: building and running it, what each scenario times, and the JSON report |

These are the steps. Why mvmd behaves as it does is in `docs/architecture/`, which each step names.

## Who answers for what on a cluster

Checked against ADR 0120 items 1 and 2 and the documents the table links, at commit 97027c0a84c65ab864ecae70c6e126debb7d3579; the check statement above does not cover this section.

A cluster that runs mvmd is its operator's: we run none for users, and garam reaches a cluster only through what garam's own install sets up ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 1 and 2).

| Concern | The cluster's operator | This repository | garam |
|---|---|---|---|
| Nodes, Kubernetes, the network, capacity | answers for them | the node requirements and the node agent's `mvmd.garam.sh/NodeReady` check ([kubernetes-node.md](./kubernetes-node.md)) | nothing |
| Installing and upgrading mvmd | runs them ([cluster-install.md](./cluster-install.md), [cluster-upgrade.md](./cluster-upgrade.md)) | the bundle, the order, the window and `mvmctl cluster upgrade-check` | nothing |
| Security of the cluster and its data, and the signing policy | answers for them; owns the `TrustPolicy` | secure defaults, and the checks the policy drives | its own credentials only |
| The gateway's key and the keys of models and APIs | holds them, in Secrets of the gateway's namespace ([cluster-keys.md](./cluster-keys.md)) | the sealing, done by the node agent | reads the routes' names, never a key |
| Snapshots and backups | decides where they are kept | the format and the store's options | nothing |
| Which workspaces run, for whom | decides what garam's install may do | the API | asks through what it was granted |

naru's operator steps that still apply, for checking and upgrading a host and verifying a release, joined this repository with naru ([ADR 0077](../architecture/adr/0077-naru-joins-this-repository-with-its-history-its-units-keep-their-paths-and-its-decisions-keep-their-numbers-under-docs-architecture-naru.md)) and are in [naru/](./naru/), as naru wrote them. The steps of the old cluster's hosts, control members, signer, proxy and Machines across hosts were removed with it by PR #1250 (garamsh/mvmd#1148):

| File | Covers |
|---|---|
| [naru/check-a-host.md](./naru/check-a-host.md) | Checking that a host meets the conditions naru runs under |
| [naru/upgrade-a-host.md](./naru/upgrade-a-host.md) | Upgrading a host |
| [naru/verify-a-release.md](./naru/verify-a-release.md) | Verifying a naru release |

## What mvmd keeps

| What | Where | Survives an mvmd restart | Survives a host reboot |
|---|---|---|---|
| Machine records, request IDs, exec records, the fencing deadline and the Machines' own fences | `mvmd.db` in the state directory | yes | yes, but the deadline and the fences are not armed |
| Root disks and disks | `disks/` | yes | yes |
| Snapshots and disk snapshots | `snapshots/`, `disk-snapshots/` | yes | yes |
| Boot sets a client added | `boot-sets/` | yes | yes |
| The image cache | `images/` | yes | yes |
| Each Machine's supervisor and VMM | processes of the host | yes, until the recorded fencing expiry | no |
| Each Machine's tap and the nftables table `mvmd` | the host's network | yes, and mvmd replaces the table from its records before it serves a call | no: a tap is made when its Machine starts |
| The event log, the results of probes | mvmd's memory | no | no |

Sources: `docs/architecture/runtime.md` §State and stability, §Fencing and §Network.

## What an operator cannot do today

Each is an issue, linked here, and none is worked around in the steps:

- There is no command line client ([#812](https://github.com/garamsh/mvmd/issues/812)). The runtime API is gRPC on a Unix socket, and its Go client is `lib/runtimeapi/`. Every step below that says "ask the node" is a call of that client.


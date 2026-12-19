# Operations

What an operator does to install mvmd on a host, upgrade it while Machines run, and recover it after a failure.

Checked against commit 01ddc72743a984b10756284d9e848e08bef6f4b9 of garamsh/mvmd, by reading the code and the architecture documents it cites. The configuration example was run through mvmd's own parser, the unit file through `systemd-analyze verify`, and `mvmd` was built and started on the memory Driver. Nothing here was run against a real VMM, a real nftables table or a real cgroup tree; a step that rests on reading alone says so. A claim holds for that commit and promises nothing about later ones.

## Documents

| File | Covers |
|---|---|
| [install.md](./install.md) | The packages, or what to place where by hand, the configuration, the unit and its permissions, boot sets, the first start |
| [upgrade.md](./upgrade.md) | Replacing mvmd while Machines run: what survives a restart, the order, a package upgrade, a rollback |
| [recovery.md](./recovery.md) | After an mvmd crash, after a host reboot, and when the state directory is damaged or lost |
| [kubernetes-node.md](./kubernetes-node.md) | A Kubernetes node of the operator's cluster: its requirements, the shim and its runtime handlers on Talos and on Debian 13 with kubeadm or k3s, and the `mvmd.garam.sh/NodeReady` condition the node agent writes |
| [kubernetes-cluster.md](./kubernetes-cluster.md) | Installing mvmd's install bundle on the operator's Kubernetes cluster: what it needs first, the Secrets the operator makes, the chart's values, and the plain manifests |
| [display.md](./display.md) | A workspace with a screen: the `display` plugin's services, building it, and a template that prebakes it, reached through the node API's port proxy |
| [bench.md](./bench.md) | Measuring a Sandbox's latency with `mvm-bench`: building and running it, what each scenario times, and the JSON report |

These are the steps. Why mvmd behaves as it does is in `docs/architecture/`, which each step names.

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

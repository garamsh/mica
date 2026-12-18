# Operations

What an operator does to install mvmd on a host, upgrade it while Machines run, and recover it after a failure.

Checked against commit 01ddc72743a984b10756284d9e848e08bef6f4b9 of garamsh/mvmd, by reading the code and the architecture documents it cites. The configuration example was run through mvmd's own parser, the unit file through `systemd-analyze verify`, and `mvmd` was built and started on the memory Driver. Nothing here was run against a real VMM, a real nftables table or a real cgroup tree; a step that rests on reading alone says so. A claim holds for that commit and promises nothing about later ones.

## Documents

| File | Covers |
|---|---|
| [install.md](./install.md) | The packages, or what to place where by hand, the configuration, the unit and its permissions, boot sets, the first start |
| [upgrade.md](./upgrade.md) | Replacing mvmd while Machines run: what survives a restart, the order, a package upgrade, a rollback |
| [recovery.md](./recovery.md) | After an mvmd crash, after a host reboot, and when the state directory is damaged or lost |
| [cluster-input.md](./cluster-input.md) | What the provisioning puts on each host of a new cluster: the packages, the state disk, the network, the cluster file, mvmd's template |
| [new-cluster.md](./new-cluster.md) | Bootstrapping a new cluster of three package hosts with no init: the signers, orch, and each host's enrollment and admission, and a host that runs Machines alone |
| [proxy-hosts.md](./proxy-hosts.md) | On a cluster of package hosts: each host's LAN interface, the proxy hosts' `mvm-proxy` and flags, the proxy role, the mesh pool and the proxy exposures |
| [egress-gateway.md](./egress-gateway.md) | What a host needs for its Machines' egress gateway, how a caller puts a secret and binds it, which clients honour the proxy variables and the CA, and a direct exception for one that does not |
| [kubernetes-node.md](./kubernetes-node.md) | A Kubernetes node of the operator's cluster: its requirements, the shim and its runtime handlers on Talos and on Debian 13 with kubeadm or k3s, and the `mvmd.garam.sh/NodeReady` condition the node agent writes |
| [kubernetes-cluster.md](./kubernetes-cluster.md) | Installing mvmd's install bundle on the operator's Kubernetes cluster: what it needs first, the Secrets the operator makes, the chart's values, and the plain manifests |
| [bench.md](./bench.md) | Measuring a Machine API's latency with `mvm-bench`: building and running it, what the cold and resume scenarios time, and the JSON report |

These are the steps. Why mvmd behaves as it does is in `docs/architecture/`, which each step names.

naru's operator steps, for the hosts, the control members, the signer and the Machines across hosts, joined this repository with naru ([ADR 0077](../architecture/adr/0077-naru-joins-this-repository-with-its-history-its-units-keep-their-paths-and-its-decisions-keep-their-numbers-under-docs-architecture-naru.md)) and are in [naru/](./naru/), as naru wrote them:

| File | Covers |
|---|---|
| [naru/first-hosts.md](./naru/first-hosts.md) | The first hosts |
| [naru/check-a-host.md](./naru/check-a-host.md) | Checking that a host meets the conditions naru runs under |
| [naru/set-up-a-single-host.md](./naru/set-up-a-single-host.md) | Setting a host up as a single host with one command, as garam does, and what it answers |
| [naru/run-machines-across-hosts.md](./naru/run-machines-across-hosts.md) | Running Machines across hosts |
| [naru/upgrade-a-host.md](./naru/upgrade-a-host.md) | Upgrading a host |
| [naru/rotate-a-host.md](./naru/rotate-a-host.md) | Rotating a host's key pair |
| [naru/renew-or-revoke-a-person.md](./naru/renew-or-revoke-a-person.md) | Renewing or revoking a person |
| [naru/recover-a-member-or-host.md](./naru/recover-a-member-or-host.md) | Recovering a lost control member or host |
| [naru/recover-the-control-plane.md](./naru/recover-the-control-plane.md) | Recovering the control plane |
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

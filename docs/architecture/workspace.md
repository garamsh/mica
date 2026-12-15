# Workspace

What a workspace is to its caller on a cluster, and what a desktop takes from mvmd: the standard resources it is, the extension points our sleep, wake and restore use, the node API beside them, the gateway's boundary, snapshots, and who runs where.

Nothing below is built. Each part is built by a `첫 판` (first version) issue of garamsh/mvmd; the PR that builds a part states that part here as built. Until then [naru/machines.md](./naru/machines.md), [naru/orch.md](./naru/orch.md) and [naru/egress.md](./naru/egress.md) describe the code that runs.

## Current decisions

### The first version's scope

- The first version is for clusters. On a desktop garam runs a bot in an OS sandbox of its own, the engine using the PC's login, and mvmd provides only the egress gateway, run on its own ([ADR 0124](./adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) items 1 to 4).
- Next version: the desktop microVM with its single-host store, plugins and `TrustPolicy`; nested virtualization, GPU and an Android emulator; Cloud Hypervisor v55 (items 7, 8).

### The interface

- A workspace is a kubernetes-sigs/agent-sandbox `Sandbox` (`agents.x-k8s.io/v1beta1`), with `SandboxTemplate`, `SandboxWarmPool` and `SandboxClaim`; its isolation is a `RuntimeClass` whose handler is mvmd's containerd shim ([ADR 0118](./adr/0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 1).
- The classes are `mvmd-light` (Firecracker, a cluster's default) and `mvmd-computer` (Cloud Hypervisor) (item 3).
- The node agent's node API serves wake, pause, exec, the terminal and files at the endpoint in a Sandbox annotation (item 4).

### Under the interface

| Technique | Carried by | ADR 0118 item |
|---|---|---|
| Sleep in memory, on the node's disk | condition `mvmd.garam.sh/Sleep`, in-place Pod resize | 2 |
| Suspended keeps memory | the shim snapshots before the Pod ends; the next Pod restores | 2 |
| Wake on the node | the node agent, the Pod still bound | 2 |
| Create from a template | annotation `mvmd.garam.sh/template-snapshot`; a warm pool's Pods restored at claim | 2 |
| Kubernetes sees a sleeper as running | the shim answers running; no Pod probes; `mvmd.garam.sh/GuestReady` | 2 |
| Lazy memory, pre-read | our userfaultfd handler (Firecracker) | 2 |
| Network slot pool | the node agent | 2 |

A wake grows the Pod's memory after it, on a node reserve (item 2). Every technique is in the first version, merged in item 17's order, each with mvm-bench numbers.

### Plugins

- A plugin is a signed EROFS extension layer (an OCI artifact), one copy per node, hot-plugged as a read-only disk and merged over `/usr`, `/opt` and `/etc` by the Guest Agent; chosen by the annotation `mvmd.garam.sh/plugins` on a SandboxTemplate or a Sandbox, its state in `mvmd.garam.sh/plugins-status`, a restart asked by `mvmd.garam.sh/restart-requested` when a plugin needs hardware ([ADR 0122](./adr/0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md)).

### Resources of our own

- `EgressPolicy`, `SandboxSnapshot` and `TrustPolicy` (ADR 0122 item 13) only, each for the reason ADR 0118 §Where a resource of our own stays gives.

### The gateway and secrets

- `mvm-egress` is a workspace's only way out: proxy and `CONNECT`, 80 and 443 by SNI and Host, DNS; UDP, QUIC, ICMP and IPv6 dropped, DNS excepted (items 6, 7).
- On a desktop the gateway runs as the user's own process and knows a workspace by the Unix socket its connection came in on, not by a source address; garam's sandbox shows a bot its own sockets only ([ADR 0124](./adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) items 4 to 6).
- A secret binds to a host and a path prefix; run configuration holds no secret, only names the gateway substitutes (items 7, 9).
- A cluster's gateway holds an organization's secrets, a PC's that PC's personal secrets (item 10).

### Snapshots

- An OCI artifact in an OCI Image Layout directory on the node; S3 when a workspace moves between nodes, due at the triggers item 8 names (item 8).
- A workspace with a VFIO device has no snapshot and sleeps only in memory (item 14).

### Who runs where

- We run no bot cluster for users: an organization's workspace runs on a cluster the organization runs and connects to garam; aurora's bot nodes are our test cluster ([ADR 0120](./adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 1, 2).
- A cluster is installed from one bundle (a Helm chart and the same manifests; the shim as a Talos extension or the `mvmd-node` package), connected by `mvmctl cluster connect` and reached through the connection the cluster's `mvm-connect` dials out to garam, or directly where the operator exposes it (OIDC with `org` and `aud: mvmd-cluster:<id>` or a service account token, RBAC per namespace on group `garam:org:<org>`, AuthZEN at the node API; [ADR 0121](./adr/0121-garams-token-for-a-connected-cluster-names-the-organization-in-claim-org-and-the-cluster-in-aud-and-the-registration-file-is-a-versioned-clusterregistration-amending-adr-0120-item-3.md)), and upgraded in a fixed order within a one-minor window (ADR 0120 items 3 to 6).

- Personal bots on a PC only, in garam's sandbox; servers and clusters run an organization's bots only (item 10).
- An organization's bot uses Claude with an API key, put in by the gateway as an organization secret; a subscription only through a sign-in inside the workspace ([ADR 0119](./adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md)).
- On a cluster the engine runs inside the VM as a plugin, with its own tools; a port is exposed through the node API, which answers a preview URL ([ADR 0123](./adr/0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) items 3, 7, [ADR 0124](./adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9).

## Rationale

- Why standards are the interfaces and our technology goes under them, and the options weighed: [ADR 0118](./adr/0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) §Principle, §Options considered.
- What it amends of the gateway, the run configuration, snapshots and the Machine API: ADR 0118 §What this amends.

## Open questions

- Whether Cloud Hypervisor snapshots a VM with a virtiofs mount, for a template of `mvmd-computer` with a host directory.
- Nested virtualization, GPU and an emulator on a cluster: measured on the bot nodes before they are decided.

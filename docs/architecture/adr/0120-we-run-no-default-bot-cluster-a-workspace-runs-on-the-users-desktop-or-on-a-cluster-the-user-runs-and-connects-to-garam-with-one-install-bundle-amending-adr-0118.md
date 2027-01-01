# ADR 0120: We run no default bot cluster; a workspace runs on the user's desktop or on a cluster the user runs and connects to garam, installed from one bundle, amending ADR 0118

> Status: accepted; item 4 amended by [ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md); item 3 amended by [ADR 0121](./0121-garams-token-for-a-connected-cluster-names-the-organization-in-claim-org-and-the-cluster-in-aud-and-the-registration-file-is-a-versioned-clusterregistration-amending-adr-0120-item-3.md); item 1 amended by [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md); item 3 superseded, and items 2, 4 and 7 amended, by [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md); item 2 amended by [ADR 0260](./0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

sauce decided on 2026-12-16, relayed by cupa (COO) to the lead, that the workspace structure of [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) stands and that our service offers no default bot cluster. A user runs agents by connecting a desktop, or by running a cluster with micad and connecting it to garam. We are the broker; the user holds the right to operate the cluster and the responsibility for its security. The reason given is that we cannot yet operate infrastructure at that scale; a cluster of ours may be offered later. This replaces the 2026-12-12 plan of a default bot cluster on aurora with run limits per plan. ADR 0118 was written with the aurora bot node pool as "the cluster". sauce also decided the same day that a personal bot runs on one PC only and that only an organization connects a cluster, and that plans priced by bots' running time are dropped, with the pricing frame decided later on garam's side.

## Decision

1. **We run no bot cluster for users, and only an organization connects one.** A workspace runs on the user's desktop (ADR 0118 item 5) or on a cluster the user runs. aurora's bot nodes are our own test cluster: measurements, the conformance suite and upgrade rehearsals run there, and no user's workspace does.
2. **Who is responsible for what.**

   | Concern | The cluster's operator (the user) | This repository | garam |
   |---|---|---|---|
   | Nodes, Kubernetes, the network, capacity | yes | node requirements, checks | no |
   | Installing and upgrading MICA | runs it | the bundle, the order, the compatibility window | no |
   | Security of the cluster and its data | yes | secure defaults (items 3, 4) | its own credentials only |
   | The gateway key and organization secrets | holds the private key in the cluster | the sealing format (ADR 0104) | seals to the public key, never holds a value in clear |
   | Snapshots and backups | where they are kept, whether S3 is set (ADR 0118 item 8) | the format and the store options | no |
   | Which workspaces run, for whom | grants garam access | the API | asks through the granted access |
3. **Connecting a cluster to garam.** The operator runs one command of the bundle, `mica cluster connect`, which writes a registration file and the cluster-side objects, and gives the file to garam:
   - **Authentication (ADR 0118 item 16, #1071).** The API server trusts garam as an OIDC issuer through its structured authentication configuration, with a claim naming the organization; garam calls the API server and the node API with its token. Where an operator cannot change the API server's flags, a service account token the command makes is the alternative, rotated by the operator.
   - **Authorization.** On the API server, RBAC: a Role in each namespace the operator gives garam, allowing the agent-sandbox resources, `Secret`, `EgressPolicy` and `SandboxSnapshot` there and nothing else. At the node API and the gateway, AuthZEN with garam as the decision server when the operator sets it, the built-in rule (a caller's own workspaces) otherwise (ADR 0118 item 10).
   - **What the file holds.** The cluster's id, the connection agent's client certificate request, the namespaces granted, the cluster gateway's public key for sealing organization secrets (ADR 0104, [ADR 0119](./0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 1), the CloudEvents sink garam gives for usage and limits (ADR 0118 item 6), and the MICA version.
   - **Reach: the cluster dials out by default.** Most clusters are behind NAT, and an API server opened to the internet is not something to recommend. The bundle's connection agent, \`mica-connect\`, a Deployment, holds a connection out to garam, authenticated by mutual TLS with a certificate garam issues against the registration, and garam's calls to the API server and to the node API come back over it. The agent forwards each call with garam's token as it came and adds no authority of its own: authentication and authorization are the ones above, done by the API server and the node API. A node API call (a wake, an exec, a file) goes from the agent straight to that node's agent API inside the cluster, not through the API server, so a wake from memory or the node's disk keeps ADR 0118 item 17's targets with one hop in the cluster added. Direct reach, the API server and a node API address exposed through Gateway API with garam calling in, is an option the operator chooses instead.
4. **One install bundle per release.** A Helm chart `mica`, and the same objects rendered as plain manifests, at the release's version:
   - the CRDs: agent-sandbox's at the version pinned by the release, `EgressPolicy`, `SandboxSnapshot`;
   - the RuntimeClasses `mica-light` and `mica-computer`;
   - agent-sandbox's controller at that version;
   - `mica-controller` with its admission webhook (ADR 0118 Consequences, #1079);
   - the node agent DaemonSet (micad and the supervisor with it) and the gateway DaemonSet, on nodes the operator labels;
   - the connection agent \`mica-connect\`, and, when the operator chooses direct reach, the node API's Gateway API route.

   The shim is on the node, not in the chart: on Talos as our system extension, which the operator adds to the nodes' schematic; on other distributions from the `mica-node` package of our apt and dnf repositories ([ADR 0116](./0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md)), which also places containerd's runtime handler. The chart refuses to install where its checks fail.
5. **Node requirements, checked by the node agent at start and reported on the Node.** x86_64; `/dev/kvm`, on bare metal or a VM with nested virtualization (slower, ADR 0118 item 17's numbers are measured both ways); the kernel modules kvm, tun, vhost_vsock and nf_tables; cgroup v2; containerd 2; a Kubernetes minor version where in-place Pod resize is GA, the chart refusing an older one. Supported in the first version: Talos, and Debian 13 with kubeadm or k3s. A GPU, an Android emulator and nested virtualization inside a workspace on a cluster stay decided after measurement (ADR 0118 item 14).
6. **Upgrades.** Every part of a release carries the release's version. Compatibility window: a node agent and shim of the previous minor work with the current controller and chart, so nodes upgrade one at a time; the guest agent negotiates its version (ADR 0118 item 12); a snapshot names its format version in its `artifactType`, and a release restores the previous minor's snapshots. The order, which `mica cluster upgrade-check` verifies before it starts: CRDs, then the controller and webhook, then the gateway, then each node's agent and shim. A node agent's restart keeps its VMs (ADR 0118 Consequences); a new VMM or shim applies to VMs started after it, and template snapshots are taken again. A node whose upgrade reboots it (a Talos extension) has its workspaces taken to `Suspended` first and restored on that node. A rollback within the window is the previous chart; no CRD version is removed within a minor.
7. **Operator documents** live in `docs/operations/`: install a cluster, connect it to garam, upgrade it, and what the operator answers for.

## What this amends

- ADR 0118 §Context names the aurora bot node pool as "the cluster": a cluster is now one the user runs, and aurora's bot nodes are our test cluster (item 1).
- ADR 0118 item 17: the numbers are measured on our test cluster and on a desktop; they describe those, not a user's cluster.
- ADR 0118 item 8's triggers for an S3 store become the operator's to judge on their cluster; the store stays an option of the bundle.
- ADR 0118 item 10 stands: a personal bot runs on one PC only, a cluster runs an organization's bots only, and only an organization connects a cluster.

## Consequences

- The first version's work moves to the bundle, its checks, the connection, upgrades and the operator documents; work that assumed we operate a cluster becomes test-cluster work or the next version.
- The user's cluster is outside what we can observe: a fault there reaches us only as a report, so the bundle's checks and the node agent's reported conditions carry the diagnosis.
- garam holds, per connected cluster, a token or OIDC trust and a public key, and no node access.

## Options considered

- **A default cluster on aurora with plan limits (2026-12-12).** Replaced by sauce: we cannot operate it at the scale it needs yet.
- **An operator of ours (one CRD for the whole install).** A Helm chart and plain manifests are what an operator already runs; an install operator can come later without changing the objects.
- **Installing the shim by a privileged DaemonSet that writes to the host (as kata-deploy does).** Talos's read-only root refuses it, and a package or a system extension is what each distribution already updates.

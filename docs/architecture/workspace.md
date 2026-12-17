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
- Each class is a containerd runtime handler of the same name, of type `io.containerd.mvmd.v2`; the shim forwards every Task API call to the node agent over the [shim API](./shim-api.md) and runs no VM, and the node agent picks the VMM by the handler and runs a sandbox's VMM in the Pod's cgroup ([ADR 0126](./adr/0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) items 1 to 5). A RuntimeClass's `overhead` covers the VMM and what runs beside it, and its node selector `mvmd.garam.sh/node: "true"` keeps a Pod on nodes with the shim (item 6).
- The node agent's node API serves wake, pause, exec, the terminal and files at the endpoint in a Sandbox annotation (item 4), and restart and ports (ADR 0122 item 11, ADR 0124 item 9).
- The node agent, `mvm-node`, keeps a Pod's sandbox as a record and runs the Pod's one container as a Machine on the mvmd of its handler, from the image its spec pins by digest; its records are a file, and the VMs outlive the node agent. The node API finds a Sandbox's VM as the Pod of the same namespace and name, and its first calls are wake, pause and exec, each authorized as its one action before the Sandbox is looked up ([ADR 0155](./adr/0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-mvmd-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md)).

### The node API's identity and authorization

- mvmd knows no client. A caller is a program the operator grants, by default one in the cluster with a projected ServiceAccount token of audience `mvmd-node-api`; the Sandbox resources themselves are authorized by the API server ([ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) items 1, 3).
- Authentication: OIDC/JWT checked locally against each configured issuer's JWKS, the cluster's own service account issuer read from the API server; or mutual TLS 1.3 against an operator's X.509 CA or a SPIFFE trust domain. Each ends as one caller (name, source, issuer, groups, attributes); one credential per request, none anonymous (items 2 to 4).
- Certificates come from the operator's CA (cert-manager, SPIRE, an ACME or EST client the operator runs); the node agent only reads and reloads files and runs no enrollment (item 5).
- Authorization: one AuthZEN Access Evaluation per call when a decision server is set (subject `caller`, resource `sandbox` `<namespace>/<name>`, actions `sandbox.wake`, `sandbox.pause`, `sandbox.restart`, `sandbox.exec`, `sandbox.file.read`, `sandbox.file.write`, `sandbox.terminal`, `sandbox.port.expose`, `sandbox.port.list`, `sandbox.port.close`); otherwise a SubjectAccessReview for a verb on a subresource of `sandboxes` (`wake`, `pause`, `restart`, `exec`, `terminal`, `files`, `ports`), granted by binding the bundle's `mvmd-node-api` ClusterRole (items 6, 7).
- Every failure refuses; decisions are cached 5 seconds by default; the decision server's timeout is 250 ms by default (item 8).
- Errors are RFC 9457 problems typed `tag:mvmd.garam.sh,2026:node-api/<name>`: `unauthenticated` 401, `forbidden` 403, `authorization-unavailable` 503 (item 9). The settings are under `nodeAPI.authentication` and `nodeAPI.authorization`, the chart's values by the same names (item 10).
- `mvm-node` serves the node API on `:7443` (`--node-api-address`) over TLS 1.3 when `--node-api-config` names its configuration file, whose `nodeAPI` section it reads and rereads on change, a change bringing a new authenticator, authorizer and empty decision cache; the serving pair and every bundle file are reread when they change. The node agent reaches the API server as its own ServiceAccount for the cluster issuer's keys, SubjectAccessReviews and, when the decision server takes a ServiceAccount token, a TokenRequest for it ([ADR 0158](./adr/0158-mvm-node-reads-the-node-apis-settings-from-the-nodeapi-section-of-a-yaml-file-it-rereads-serves-on-port-7443-and-takes-the-decision-servers-serviceaccount-token-by-tokenrequest.md)). The code is `host/internal/node/nodeauth/`.
- An AuthZEN resource carries the Sandbox's namespace, name, uid and labels. When a decision server is set the node agent reads the labels of a Sandbox it runs at each call, a `get` of the Sandbox's metadata from the API server's cache, which needs `get` on `sandboxes` in `agents.x-k8s.io` for its ServiceAccount; one it does not run, or the cluster does not hold, has an empty map, a failed read refuses, and a decision is cached by the labels, so a relabelled Sandbox is decided again. The node API therefore needs the API server under every configuration ([ADR 0159](./adr/0159-the-node-agent-reads-a-sandboxs-labels-for-the-decision-server-from-the-api-server-at-each-call-by-a-metadata-get-and-caches-a-decision-by-them-amending-adr-0158-item-6.md)).

### Under the interface

| Technique | Carried by | ADR 0118 item |
|---|---|---|
| Sleep in memory, on the node's disk | condition `mvmd.garam.sh/Sleep`, in-place Pod resize | 2 |
| Suspended keeps memory | the shim snapshots before the Pod ends; the next Pod restores | 2 |
| Wake on the node | the node agent, the Pod still bound | 2 |
| Create from a template | annotation `mvmd.garam.sh/template-snapshot`; a warm pool's Pods restored at claim | 2 |
| Kubernetes sees a sleeper as running | the shim answers running; no Pod probes; `mvmd.garam.sh/GuestReady` | 2 |
| Lazy memory, pre-read | our userfaultfd handler (Firecracker) | 2 |
| Network slot pool | mvmd's network adapter, `network.slot_pool` ([ADR 0153](./adr/0153-mvmds-network-adapter-keeps-a-pool-of-prepared-taps-each-with-addresses-of-its-own-renamed-to-a-machines-tap-at-apply-and-back-at-withdraw-amending-adr-0011-and-adr-0012.md)) | 2 |

A wake grows the Pod's memory after it, on a node reserve (item 2). Every technique is in the first version, merged in item 17's order, each with mvm-bench numbers.

### The cluster's limit

- Built: `mvm-controller` refuses a Sandbox's create with HTTP 429 and reason `machine-limit`, which garam shows as `Queued` (garam#2869), when the cluster already holds `--max-sandboxes` Sandboxes in all namespaces; 0, the default, is no limit, and a change to a Sandbox that exists is always allowed (ADR 0118 Consequences). The count is the API server's, taken before the create is allowed, so Sandboxes created at the same moment can each see it under the limit and together pass it by as many as came at once. A namespace's count is a ResourceQuota; there is no limit per caller in the first version.
- Not yet built: the chart that installs `mvm-controller` and registers its webhooks (#1112).

### Plugins

- A plugin is a signed EROFS extension layer (an OCI artifact), one copy per node, hot-plugged as a read-only disk and merged over `/usr`, `/opt` and `/etc` by the Guest Agent; chosen by the annotation `mvmd.garam.sh/plugins` on a SandboxTemplate or a Sandbox, its state in `mvmd.garam.sh/plugins-status`, a restart asked by `mvmd.garam.sh/restart-requested` when a plugin needs hardware ([ADR 0122](./adr/0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md)).
- Built: the format in `lib/plugin/` (media types, the config blob's type and JSON schema, the tag `<version>-<os ID>-<VERSION_ID>-<architecture>`), and `mvmctl plugin build`, which installs a Feature and its `dependsOn` closure in a builder Machine through the Machine API on each base, keeps what they wrote under `/usr`, `/opt` and `/etc` by comparing two `find` snapshots, drops scratch trees, package databases and a machine's secrets, refuses any other write or removal and any entrypoint, lifecycle command or container setting with the paths named, and makes the usr and etc EROFS layers with the converter's mkfs.erofs, the etc layer carrying the `containerEnv` in `/etc/profile.d/` ([ADR 0152](./adr/0152-mvmctl-plugin-build-installs-a-feature-in-a-builder-machine-keeps-its-writes-under-usr-opt-and-etc-by-a-snapshot-diff-and-plugin-push-signs-with-a-key-as-a-sigstore-bundle-referrer.md) items 1 to 4, 6).
- Built: `mvmctl plugin push` copies a build's OCI layout to a registry and, with a PEM ECDSA P-256 key, pushes a Sigstore bundle over each manifest as its OCI 1.1 referrer, which `lib/trust` verifies; keyless and Notation signatures are made by their own tools after the push (item 5).

### Resources of our own

- `EgressPolicy`, `SandboxSnapshot` and `TrustPolicy` (ADR 0122 item 13) only, each for the reason ADR 0118 §Where a resource of our own stays gives.

### Signatures

- Built: a cluster's `TrustPolicy` is one cluster-scoped resource named `default`, its Go type and CRD in `lib/workspaceapi/`; no policy trusts nothing and requires nothing ([ADR 0149](./adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md) item 1).
- It is the cluster operator's. mvmd only reads it; garam reads it and writes it only where the operator turns that on in garam's chart values, whose RBAC garam's chart makes (item 2).
- Built: `lib/trust` checks the signatures its caller fetched for an artifact's sha256 digest: a cosign Sigstore bundle by a trusted PEM key or keyless identity (against the policy's Sigstore trusted root or the public-good one), or a Notation JWS or COSE envelope of `notary.x509` whose chain reaches a trusted certificate and whose signing certificate holds a trusted identity; no revocation check (items 3 to 5).
- The verdict is `Verified`, `Unsigned` or `Untrusted`, allowed unless a signature is required and it is not `Verified`; an unverified artifact is reported either way (item 6). A policy holds no secret (item 7).
- Built: `mvm-controller`'s image webhooks, for a Pod of an mvmd RuntimeClass, resolve each new image (every one on a create, a changed one on an update) to its digest with the Pod's pull secrets and check the cosign and Notation signatures referring to it; the mutating one replaces a tag a trusted signer signed by `<image>@<digest>` and writes `mvmd.garam.sh/sbom`, a JSON object of each container's SBOM referrer, empty when none; the validating one, when a signature is required, refuses an image not verified, not pinned, or not checked for a registry failure or `--image-check-timeout`, and otherwise allows with a warning for each image not verified ([ADR 0157](./adr/0157-mvm-controller-pins-a-pods-signed-image-tag-to-its-digest-in-a-mutating-webhook-refuses-in-a-validating-one-only-when-a-signature-is-required-and-records-each-images-sbom-in-an-annotation.md)).
- An unreadable `TrustPolicy` refuses an mvmd Pod with 503; a cluster without the CRD has none (ADR 0157 item 7).
- Not yet built: the node agent's plugin pull (#1124), which calls it, and the chart that installs the CRD, registers the image webhooks and grants `mvm-controller` `get` on Secrets and the `TrustPolicy` (#1112).

### The gateway and secrets

- The egress gateway, `sluice` (garamsh/sluice, ADR 0151), is a workspace's only way out: proxy and `CONNECT`, 80 and 443 by SNI and Host, DNS; UDP, QUIC, ICMP and IPv6 dropped, DNS excepted (items 6, 7).
- On a desktop the gateway runs as the user's own process and knows a workspace by the Unix socket its connection came in on, not by a source address; garam's sandbox shows a bot its own sockets only ([ADR 0124](./adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) items 4 to 6).
- A secret binds to a host and a path prefix; run configuration holds no secret, only names the gateway substitutes (items 7, 9).
- Built: `lib/podpolicy` refuses a guest's pod spec that holds a secret — a `secretKeyRef` env, an `envFrom` secret, a secret volume, a projected secret source, in every container and init container; `imagePullSecrets`, ConfigMap references and plain env values are allowed ([ADR 0119](./adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 4, no exception).
- Built: `mvm-controller`'s admission webhook refuses a Pod of an mvmd RuntimeClass (by default `mvmd-light` and `mvmd-computer`, set by `--runtime-classes`) that holds a secret reference as `lib/podpolicy` judges it, a liveness, readiness or startup probe (ADR 0118 item 2), or a `hostPath` volume (item 11), naming each field and no value; a Pod of any other RuntimeClass, or of none, is not looked at.
- A cluster's gateway holds an organization's secrets, a PC's that PC's personal secrets (item 10).

### Snapshots

- An OCI artifact in an OCI Image Layout directory on the node; S3 when a workspace moves between nodes, due at the triggers item 8 names (item 8).
- A workspace with a VFIO device has no snapshot and sleeps only in memory (item 14).

### Who runs where

- We run no bot cluster for users: an organization's workspace runs on a cluster the organization runs; aurora's bot nodes are our test cluster ([ADR 0120](./adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 1, 2).
- A cluster is installed from one bundle (a Helm chart and the same manifests; the shim as a Talos extension or the `mvmd-node` package) and upgraded in a fixed order within a one-minor window (ADR 0120 items 4 to 6). A service reaches it only through a program of its own in the cluster, which creates Sandboxes through the API server and calls the node API as the operator's RBAC grants; mvmd ships no connect command or connection agent ([ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 1, superseding ADR 0120 item 3 and [ADR 0121](./adr/0121-garams-token-for-a-connected-cluster-names-the-organization-in-claim-org-and-the-cluster-in-aud-and-the-registration-file-is-a-versioned-clusterregistration-amending-adr-0120-item-3.md)). Who answers for what is [ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) §Who is responsible for what.

- Personal bots on a PC only, in garam's sandbox; servers and clusters run an organization's bots only (item 10).
- An organization's bot uses Claude with an API key, put in by the gateway as an organization secret; a subscription only through a sign-in inside the workspace ([ADR 0119](./adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md)).
- On a cluster the engine runs inside the VM as a plugin, with its own tools; a port is exposed through the node API, which answers a preview URL ([ADR 0123](./adr/0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) items 3, 7, [ADR 0124](./adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9).

## Rationale

- Why standards are the interfaces and our technology goes under them, and the options weighed: [ADR 0118](./adr/0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) §Principle, §Options considered.
- What it amends of the gateway, the run configuration, snapshots and the Machine API: ADR 0118 §What this amends.
- Why one `TrustPolicy`, why `lib/trust` fetches nothing, and why a failed signature refuses nothing without a requirement: [ADR 0149](./adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md) §Options considered.
- Why a tag is pinned only when verified, why the pinning and the refusal are two webhooks, and why an unreadable `TrustPolicy` refuses: [ADR 0157](./adr/0157-mvm-controller-pins-a-pods-signed-image-tag-to-its-digest-in-a-mutating-webhook-refuses-in-a-validating-one-only-when-a-signature-is-required-and-records-each-images-sbom-in-an-annotation.md) §Options considered.
- Why the node API takes identity and authorization from standards, why ServiceAccount tokens are checked locally rather than by TokenReview, why RBAC subresources and no aggregation into `edit`, and why it fails closed: [ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) §Options considered.

## Open questions

- Whether Cloud Hypervisor snapshots a VM with a virtiofs mount, for a template of `mvmd-computer` with a host directory.
- Nested virtualization, GPU and an emulator on a cluster: measured on the bot nodes before they are decided.

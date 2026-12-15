# ADR 0118: A workspace is an agent-sandbox Sandbox on an mvmd RuntimeClass on a desktop and on a cluster, and our sleep depths, node wake and template restore go under it through its extension points from the first version

> Status: accepted
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Decided by sauce on 2026-12-15 and 2026-12-16, relayed by cupa (COO) to the lead: the principle and the first-version scope on 2026-12-15, the nine open points of the lead's v3 proposal on 2026-12-16. The proposal's diagram and its two earlier versions are outside this repository; what they decided is below.

This ADR replaces the cluster design that garamsh/mvmd#1080 asked for: a `Machine` custom resource and `mvm-controller` placing it, with shadow Pods refused. What #1080 replaces with Kubernetes and keeps (orch, the signer, the proxy's routing and the host mesh give way to the Kubernetes API, cert-manager, OIDC, Gateway API and the CNI; mvmd, the supervisor, the Guest Agent, the converter and `mvm-egress` stay) still holds. Authentication and authorization stay garamsh/mvmd#1071's, with item 10 below saying where each applies.

## Principle

Standards are adopted per interface: the resource shapes, the APIs, the events, authentication and authorization, the image and snapshot formats. The core technology that is our edge goes in under those interfaces in the first version. Where a standard cannot express it, the standard is not dropped and the technology is not deferred: it is carried through the standard's extension points (conditions, added fields, annotations, class and template parameters, the controller's implementation), and aligned when the standard grows the feature. A resource of our own exists only for what no standard interface has, with its reason in one line.

## Context

- kubernetes-sigs/agent-sandbox, release v1.0.14, API `agents.x-k8s.io/v1beta1`: `Sandbox` (one stateful Pod, a stable identity, PVCs, `operatingMode: Running | Suspended`, conditions), `SandboxTemplate`, `SandboxWarmPool`, `SandboxClaim`. Isolation is delegated to the Pod's `RuntimeClass`. Its `Suspended` terminates the Pod and keeps the PVC; a Pod snapshot is in progress upstream and not released.
- A `RuntimeClass` whose handler is a containerd shim v2 is how Kata Containers runs a Pod as a VM; `kubectl exec` and logs reach the guest through CRI.
- The edge cupa's comparison named (E2B, Fly Sprites, Docker Sandboxes, Anthropic Managed Agents): sleeping in depths that keep memory, waking on the node, creating by restoring a template snapshot, lazy memory, pre-read pages, a network slot pool, a gateway that keeps secrets out of the VM, and the same runtime on a desktop.
- The cluster is the aurora cluster's bot node pool (Talos, nested KVM, no GPU), decided on 2026-12-15 and recorded on #1080. Infra lead's answers of 2026-12-16: the bot nodes run Kubernetes v1.36.3, where in-place Pod resize is GA and on; Talos takes a runtime shim as a system extension in the bot nodes' schematic (aurora#1116), as it does Kata Containers'; there is no bare-metal node and none planned; an S3 bucket for snapshots is asked for by an aurora issue when needed.
- garam's lead asked on 2026-12-16 what the desktop's API is, where the gateway reads a secret and the allowed models, how garam reads usage and limits, and how a template mounts the PC's Claude login; items 5, 6, 10 and 11 answer.

## Decision

1. **The workspace's interface is agent-sandbox, on both a desktop and a cluster.** A workspace is a `Sandbox`; its blueprint a `SandboxTemplate`; ready workspaces a `SandboxWarmPool`; taking one a `SandboxClaim`. Isolation is a `RuntimeClass` whose handler is mvmd's own containerd shim, which Talos takes as a system extension. No `Machine` custom resource is made. The Machine API (`machines/v1alpha1`) gives way to these resources: its create, list and delete become the Sandbox resources', and its data calls become the node API of item 4.
2. **Our core technology under that interface, through extension points:**
   - **Sleep depths.** A `Sandbox` stays `operatingMode: Running` and its Pod stays bound while the node agent pauses the VM in memory or snapshots it to the node's disk. The depth is a condition of ours on the Sandbox, `mvmd.garam.sh/Sleep`, with reasons `Paused` and `NodeSnapshot`, its time and what stopped it. At the node-disk depth the node agent shrinks the Pod's memory request by in-place resize, so the scheduler sees the memory freed, and grows it back at wake.
   - **The deepest depth is the standard one.** `operatingMode: Suspended` terminates the Pod; the shim first writes the VM's snapshot to the store and records its reference in an annotation, and the next Pod restores it, so agent-sandbox's suspend keeps memory. While the store is the node's directory (item 8) the next Pod is pinned to that node by node affinity.
   - **Waking on the node.** A wake from memory or from the node's disk does not go through Kubernetes: the Pod is still running, and the node agent resumes the VM when its node API is called (item 4) or when traffic reaches it. Only a wake from `Suspended` goes through the scheduler and kubelet.
   - **Create by restoring.** A `SandboxTemplate` annotation, `mvmd.garam.sh/template-snapshot`, has the node agent boot the template once per node, snapshot it when ready and restore each new Sandbox from it with a new identity. A `SandboxWarmPool`'s members wait at the node-disk depth.
   - **Lazy memory and pre-read.** A restore maps memory through a userfaultfd handler that reads the snapshot's blobs, first the pages the template's boot touched.
   - **A network slot pool.** The node agent keeps prepared taps, addresses and nftables entries; each slot has a source address of its own, which the gateway keys on.
3. **Classes are RuntimeClasses.** `mvmd-light` (Firecracker) and `mvmd-computer` (Cloud Hypervisor) set `overhead` and `scheduling`. A feature a workspace asks for is a Pod-spec field where Kubernetes has one (device resources, volumes) and an annotation where it has not. A cluster's default is `mvmd-light`. A desktop's is `mvmd-computer`, with the user's Claude login directory read-only over virtiofs and a writable configuration directory per workspace.
4. **The node's fast path is a small API beside the standard one.** The node agent serves wake, pause, exec, the terminal and files at an endpoint it writes in an annotation on the Sandbox. `kubectl exec` and logs work too, through CRI.
5. **A desktop serves the same resources without Kubernetes.** The node agent's single-host mode serves `Sandbox`, `SandboxTemplate`, `SandboxWarmPool`, `SandboxClaim` and `RuntimeClass` at their Kubernetes REST paths (create, get, list, watch, delete, status), with the objects in a file and each validated against the schema generated from the upstream Go types. It is a subset of the Kubernetes REST API in JSON over HTTPS, not gRPC; it also serves `Secret`, `EgressPolicy` and `SandboxSnapshot`, and the node API of item 4. A caller authenticates with a client certificate by mutual TLS (#1071), the certificate a desktop's hub gives its caller included, so a kubeconfig with that certificate reaches it. One conformance suite runs against single-host mode and against a real API server, and a caller has one provider for both, the API server on a cluster and this on a desktop.
6. **The gateway is our program behind standard outer interfaces.** `mvm-egress` is a program beside mvmd and a workspace's only way out. Its outer interfaces are an HTTP forward proxy with `CONNECT`, DNS, and OpenTelemetry metrics and CloudEvents for what it records. Its core is ours: a certificate authority per workspace with name constraints, sealed secrets opened only in it, model keys and model metering in one place. Envoy's `ext_authz` and `ext_proc` gRPC services, for an operator who puts Envoy in front, are the next version. The policy is a resource of our own, `EgressPolicy`: allowed names, secret bindings by Secret name, and for a model key the allowed models and limits ([ADR 0111](./0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md)). A secret's value is a `Secret` whose data is sealed to that gateway's key ([ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md)); the caller seals it and writes the Secret, and only the gateway opens it. Usage, limits reached and requests stopped at a limit are CloudEvents the gateway sends to the sink the operator configures, each with an id a reader deduplicates on, and OpenTelemetry metrics; the first version has no query API for them.
7. **The gateway takes every way out.** Proxy and `CONNECT`, ports 80 and 443 intercepted by SNI and Host, and DNS all go through the gateway. UDP, QUIC, ICMP and IPv6 are dropped, DNS excepted. A secret is bound to a host and a path prefix, not to a host alone, so a service that reflects a request back cannot hand the value to a path it was not meant for.
8. **Snapshots are OCI artifacts, local first.** A manifest with our `artifactType`, a config blob, and fixed-size memory and disk-difference blobs named by digest, in an OCI Image Layout directory on the node or desktop. An S3 store comes when a workspace has to move between nodes. A resource of our own, `SandboxSnapshot`, gives callers snapshot, list, delete and create-from until agent-sandbox releases its Pod snapshot, which it then follows.
9. **Run configuration is not secret.** A workspace's env, args and files hold no secret. A secret is referred to by name only, and the gateway substitutes it.
10. **Who runs where, and whose secrets each gateway holds.** A personal bot runs on a PC only. A server or a cluster runs an organization's bots only, a one-person organization included. A cluster's gateway holds the organization's secrets only, sealed to the organization's gateway key; a PC's gateway holds that PC's personal secrets only, sealed to its own key, whose private half is in the OS keychain. A personal bot registered with an organization uses the organization's connectors through the organization's server, and their secrets never reach the PC. On a cluster the API server authorizes the Sandbox resources; the node API and a desktop authorize by #1071's AuthZEN, with the built-in rule (a caller's own workspaces) when no decision server is set.
11. **The Claude login is the user's own.** A desktop mounts the PC's official Claude Code login directory read-only into every workspace, written in the template as a standard `hostPath` volume with a read-only mount, which the shim attaches by virtiofs ([ADR 0110](./0110-a-machine-on-a-single-host-has-one-host-directory-attached-through-a-virtiofsd-of-its-own-that-sees-only-that-directory.md)); a cluster refuses a `hostPath` volume in a Pod of an mvmd RuntimeClass by admission, since a personal bot runs on a PC only; renewal is the PC's Claude Code's or a `claude setup-token` token's. A server's workspace is signed in inside the workspace through the terminal. Nothing of ours reads or moves the token.
12. **The Guest Agent's first version** adds the terminal (a PTY session) and version negotiation with the node agent.
13. **A display is an image, not a runtime feature.** An image with a display server and a VNC port is an ordinary workspace; its template snapshot is taken with the display up, so a new one shows a screen without booting. WebRTC is the next version.
14. **Nested virtualization, GPU and an Android emulator** are on a PC from the first version, under `mvmd-computer`. On a cluster they are decided after their measurement on the bot nodes.
15. **Image signatures can be required by policy, off by default.** A cluster checks cosign or Notation signatures by an admission policy, a desktop by the shim's pull policy; the SBOM is recorded either way.
16. **The rest of the standards.** Events are Kubernetes Events and CloudEvents, telemetry OpenTelemetry and Prometheus from every program, errors at the node API RFC 9457, identity #1071's OIDC/JWT and SPIFFE mTLS.
17. **Fast resume: every technique in the first version, in order, each with numbers.** Order: the network slot pool; pause in memory and wake on the node; the node-disk depth with in-place resize; template snapshot restore; userfaultfd lazy memory; pre-read of boot pages; `Suspended` through the store. Each step merges with mvm-bench numbers (#1081), from the call to the first response, a cold create against each depth's wake, on an aurora bot node and on a desktop. First targets on nested KVM, revised after the first run: wake from memory under 100 ms, from the node's disk under 500 ms, a create from the template under 1 s.

## Where a resource of our own stays, and why

- `EgressPolicy`: no standard resource expresses name-based egress with secret substitution.
- `SandboxSnapshot`: agent-sandbox's Pod snapshot is not released; it is followed when it is.
- The sleep condition and the annotations are carried on standard objects, not a resource.

## What this amends

- [ADR 0083](./0083-the-egress-gateway-is-a-host-service-mvmd-starts-and-manages-puts-in-a-short-lived-token-where-the-provider-issues-one-and-substitutes-only-in-headers-unless-a-secret-opts-in-to-the-body-or-query-amending-adr-0081.md) item 1: the gateway stays a program of this repository, started beside mvmd by the host's service manager on a desktop and as a node pod on a cluster, not by mvmd.
- [ADR 0051](./0051-create-machine-takes-a-command-args-env-user-and-files-which-the-machine-keeps-and-sends-at-every-boot.md): the env and files a Machine keeps hold no secret (item 9).
- [ADR 0056](./0056-a-node-local-disk-is-snapshotted-into-a-file-beside-the-disks-and-a-new-disk-is-created-from-a-snapshot.md): a snapshot is an OCI artifact in a layout directory, not a file beside the disks (item 8).
- naru [ADR 0108](../naru/adr/0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) and [ADR 0146](../naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md): the Machine API and its single-host implementation give way to the agent-sandbox resources (items 1 and 5); their code stays until the issues that replace it land.

## Consequences

- The cluster uses kube-scheduler with RuntimeClass overhead, not a placement of ours. `mvm-controller` is the sleep and snapshot controller and the fleet limit's admission webhook; a namespace's count is a ResourceQuota.
- The VMM runs in its Pod's cgroup, so kubelet accounts its memory, and the VM outlives a restart of the node agent.
- Talos needs the shim as a system extension; the shim is kept thin, talking to the node agent over a socket, so it rarely changes with mvmd.
- garam's mvmd path becomes its agent-sandbox provider with these extensions. garam's side (that provider, its login ADR, its model gateway folded into `mvm-egress`, where it keeps secrets) is garam's to decide; this repository holds only the boundary above.
- In-place Pod resize is GA and on in the bot nodes' Kubernetes v1.36.3.
- No bare-metal node exists, so a GPU on a cluster waits for one, which is a spending decision outside this ADR.

## Signs the decision was wrong

- Kubelet or the scheduler fights a Pod whose VM sleeps under it (evictions, resize refusals) more than the extension points absorb.
- agent-sandbox changes `Sandbox` in a way the extensions cannot follow.
- The desktop's REST subset drifts from a real API server despite the shared suite.
- The measured wake through a still-bound Pod is not faster than a resource of our own would give.

## Options considered

- **A `Machine` custom resource and our own placement (#1080).** Fits the technology directly but is not a standard interface; the principle carries the same technology through Sandbox's extension points.
- **Deferring the fast-resume techniques to a later version.** Rejected by sauce on 2026-12-15.
- **Kata Containers' shim and Talos extension as the handler.** Available on Talos today, but Kata owns the VMM's lifecycle and the guest agent, so the sleep depths, template restore, lazy memory and slot pool would not sit under it; our shim is taken as a system extension the same way.
- **virtual-kubelet** (#1073). Hides the nodes and still speaks Pods.
- **Envoy and CoreDNS as the gateway's implementation.** The core (a CA per workspace, sealed secrets, metering) is ours either way; Envoy in front through `ext_authz` and `ext_proc` is the next version.
- **Kubernetes on the desktop.** The REST subset gives the same client without a cluster on a user's PC.

## What changes when mvmd is published

- mvmd's code is `LicenseRef-proprietary` ([ADR 0085](./0085-mvmd-carries-no-open-source-licence-and-its-packages-and-the-images-sbom-declare-its-own-code-licenseref-proprietary-amending-adr-0080-item-1.md)); publishing needs an open licence first (#1078).

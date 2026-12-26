# Capabilities

How a Sandbox RuntimeClass says what it can do, what every Sandbox RuntimeClass does, and what each v1 capability guarantees.

## Announcement

A Sandbox RuntimeClass announces its capabilities in the annotation `sandbox.garam.sh/capabilities` on the `RuntimeClass` (`node.k8s.io/v1`).

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: example
  annotations:
    sandbox.garam.sh/capabilities: node-api/v1,node-wake/v1,suspend-memory/v1,snapshot/v1
handler: example
```

Rules:

- The value is a comma-separated list of entries `<name>/v<N>`. Space around an entry is ignored.
- `<name>` is lower-case kebab-case: `^[a-z][a-z0-9]*(-[a-z0-9]+)*$`. `<N>` is a whole number from 1, without a leading zero.
- A caller ignores an entry that does not match this form, and a name it does not know.
- The list may name several versions of the same name, such as `plugins/v1,plugins/v2`, when the implementation serves each of them. The caller uses the highest version among those it knows.
- A caller that knows a name but none of its announced versions treats the capability as not announced. A new version is an incompatible change, so a caller of `v1` cannot use `v2`.
- No annotation, or an empty one, means only the [basic functions](#basic-functions).
- An implementation announces a capability only when every node that runs the class serves it.
- A caller needs only `get`, `list` and `watch` on `runtimeclasses` in `node.k8s.io` to read the announcement.

### Choosing a RuntimeClass

A caller takes the RuntimeClass from its configuration, or picks one whose announcement holds the capabilities it needs. A caller MUST NOT hard-code a RuntimeClass name. A caller SHOULD read the announcement again when the RuntimeClass changes, and check a capability before it uses the names that capability enables.

### Versions

- A capability's version goes up only on an incompatible change: a removed or renamed field, annotation or call, a changed value format, or a weaker guarantee.
- A compatible change, such as an optional field, a new problem name or a new call, keeps the version. A caller ignores what it does not know.
- The spec's own semantic version is separate. A new capability, or a compatible change, is a minor version. A new version of a capability is a major version of the spec.
- The first release is 1.0.1. The tag `specs/sandbox-capabilities/v1.0.0` is not a release of this spec, and an implementation does not use it: a rule that speaks of the release 1.0.0 means 1.0.1.

## Basic functions

Every Sandbox RuntimeClass serves these, with or without an announcement. They use only standard Kubernetes and agent-sandbox names.

- **Create.** A Sandbox whose `spec.podTemplate.spec.runtimeClassName` names the class runs one Pod in a sandbox. Without [`multi-container`](#multi-container) the Pod has exactly one container and no init container; the implementation refuses any other Pod at admission, and a caller does not create one.
- **Delete.** Deleting the Sandbox ends its Pod and deletes the sandbox and its disk.
- **Stop and start.** `spec.operatingMode: Suspended` ends the Pod; `Running` starts a new one. Whether the disk or memory survives a stop is not guaranteed here. [`suspend-memory`](#suspend-memory) guarantees it.
- **Exec.** `pods/exec` (CRI exec) runs a command in the sandbox.
- **Root disk size.** The sandbox's root disk is the size of the container's `resources.limits.ephemeral-storage`. Without that limit it is the implementation's default.
- **Capacity.** An implementation MAY refuse a Sandbox create at admission when its capacity is full. The caller treats that refusal as retry-later.

Egress control is not a basic function. Without the [`egress`](#egress) capability, whether and how the sandbox's outbound traffic is controlled depends on the implementation.

### What an implementation may refuse

An implementation MAY refuse a Pod, at its admission or when its sandbox is created, that:

- refers to a Secret (a `secretKeyRef` or `envFrom` secret, a `secret` volume, a projected `secret` source);
- has a `hostPath` volume;
- has a liveness, readiness or startup probe.

For other Pod volumes an implementation MUST either refuse the Pod or ignore the volume, and MUST say in its documentation which it does for each volume type. A caller MUST NOT rely on a Pod volume being mounted in v1.

Known implementations: mvmd refuses secret references, `hostPath` volumes and probes, and on its classes `hostNetwork`, `hostPID`, `hostIPC` and privileged containers. It mounts an `emptyDir`, shared between the Pod's containers (a disk `emptyDir` is a directory on the VM's root disk, with a project quota at its `sizeLimit`, counted into the root disk size; `medium: Memory` is guest memory), and image volumes read-only. It ignores PVC, `configMap`, projected and CSI volumes. From its dev.10 release mvmd sizes the root disk from `ephemeral-storage`, so it passes BASE-6. mvmd admits several containers, init containers and sidecars (see [multi-container](#multi-container)). mvmd sets no limit on the count of Sandboxes; a cluster limits them with a `ResourceQuota` on `count/sandboxes.agents.x-k8s.io`.

## v1 capabilities

Each section says what v1 guarantees, what it enables, and what happens when it is not announced. Names of annotations are in [annotations.md](annotations.md); the CRDs are in [crds/](crds/); node API calls are in [node-api.md](node-api.md).

### node-api

**Guarantees.** The implementation serves the [node API v1](node-api.md) for each running Sandbox of the class, and reports where to reach it and whether the guest is ready.

**Enables.**
- Annotation `sandbox.garam.sh/node-endpoint` on the Sandbox, written by the implementation.
- Condition `sandbox.garam.sh/GuestReady` on the Sandbox, and the Pod annotation `sandbox.garam.sh/probes` that it reports on.
- Annotation `sandbox.garam.sh/exposed-ports` on the Sandbox, written by the implementation.
- All node API v1 calls: wake, pause, exec, terminal, file, files, files/search, ports, port proxy.

**Without it.** No endpoint annotation appears. The caller has only `pods/exec` and nothing else of the node API.

**Known implementations.** mvmd serves all node API v1 calls. The name `restart` under the workspace prefix, and the action `sandbox.restart`, are reserved for a later call; in v1 a restart goes through the `plugins` annotations.

### node-wake

**Guarantees.** A Sandbox's sandbox can sleep while its Pod stays bound to the node, and wakes on the node, without a new Pod, when it is used. Sleep keeps memory and disk. The Pod is seen as running while it sleeps.

**Enables.**
- Condition `sandbox.garam.sh/Sleep` on the Sandbox while it sleeps.
- Pod annotation `sandbox.garam.sh/wake-ports`: node ports that wake the sandbox on a connection.
- With `node-api`: the `wake` and `pause` calls, and any node API call waking a sleeping sandbox first.

**Without it.** A sandbox never sleeps by itself. `pause` may still be served by `node-api`, but the caller cannot assume a sleep keeps memory, and no `Sleep` condition or wake port is served.

**Known implementations.** mvmd pauses in memory (reason `Paused`), and after a set time moves the sleeper to the node's disk (reason `NodeSnapshot`). Both wake on the node. Idle sleep is the operator's setting.

### suspend-memory

**Guarantees.** `spec.operatingMode: Suspended` keeps the sandbox's memory and disk. The next Pod, after `Running`, resumes from where it stopped, on the same node. With `multi-container` this covers all of the sandbox's containers together: each one resumes where it stopped.

**Enables.**
- Annotation `sandbox.garam.sh/suspend-snapshot` on the Sandbox, written by the implementation while a suspend is held.
- The implementation adds a required node affinity to the Sandbox's `podTemplate`, so the next Pod lands on the same node, and takes it off after the restore.

**Without it.** `Suspended` stops the sandbox. Memory is lost, and the disk may be lost (basic functions).

**Known implementations.** mvmd. A suspend that fails leaves the Pod running and records a Warning event `SuspendSnapshotFailed`. A Pod with a device ends without memory (event `SuspendMemoryNotKept`). If the node is lost, the suspend is lost; snapshots do not move between nodes.

### snapshot

**Guarantees.** A caller can take a named snapshot of a running Sandbox (memory and disk), list and delete it, and create a new Sandbox from it. With `multi-container` a snapshot holds all of the sandbox's containers together, and a Sandbox made from it resumes all of them.

**Enables.**
- CRD `SandboxSnapshot` (`sandbox.garam.sh/v1alpha1`, namespaced). `spec.sandboxName` names a Sandbox of the same namespace and does not change. The implementation writes the status, with condition `Ready` and reasons `Taken`, `SnapshotFailed`, `DeviceAttached` or `VMNotRunning`. A failed snapshot is not tried again. The status's `node`, `handler`, `snapshotID` and digests are opaque to a caller.
- Finalizer `sandbox.garam.sh/snapshot`, held until the stored snapshot is deleted.
- Annotation `sandbox.garam.sh/from-snapshot` on a new Sandbox, naming a ready SandboxSnapshot of its namespace. It cannot change after create.

**Without it.** The CRD may not be installed. A caller does not create a `SandboxSnapshot` and does not set `from-snapshot`.

**Known implementations.** mvmd stores a snapshot on the node that ran the Sandbox, and a Sandbox made from it runs on that node, under the same handler and image. A Pod with a device has no snapshot (`DeviceAttached`). Moving snapshots between nodes is not built.

### template-restore

**Guarantees.** New Sandboxes of a marked `SandboxTemplate` start from a ready snapshot of the template rather than a boot. The snapshot is keyed by all the images of the template's Pod (every regular, init and sidecar container); a Sandbox whose images differ in any one boots instead. The guest gets a new hostname and machine identity. A warm pool's Sandboxes wait without running and start fast when claimed.

**Enables.**
- Annotation `sandbox.garam.sh/template-snapshot: "true"` on a `SandboxTemplate`.
- With `plugins`: annotation `sandbox.garam.sh/prebake` on the `SandboxTemplate`, the plugin sets to snapshot ahead.

**Without it.** Every Sandbox boots. The annotations are ignored.

**Known implementations.** mvmd snapshots a template once per node, after its probes pass. Until the node holds the snapshot, a Sandbox boots.

### plugins

**Guarantees.** A caller can add signed software layers to a running Sandbox, by reference, to one named container (default: the main container), and read each one's state. A plugin that needs a restart says so, and the caller can ask for one.

**Enables.**
- Annotation `sandbox.garam.sh/plugins` on a `SandboxTemplate` or a Sandbox; the Sandbox's list replaces the template's. An entry may name a `container`; without one it applies to the main container.
- Annotation `sandbox.garam.sh/plugins-status` and condition `sandbox.garam.sh/Plugins` on the Sandbox, written by the implementation.
- Annotations `sandbox.garam.sh/restart-requested` (caller) and `sandbox.garam.sh/restart-observed` (implementation).

**Without it.** The annotations are ignored. No plugin is applied and no status is written.

**Known implementations.** In mvmd a plugin is an OCI artifact of mvmd's own plugin format, built from a devcontainer Feature by mvmd's tool, and pinned by a sha256 digest; an unpinned reference is `Failed` with `NotPinned`. Signatures are checked against the `TrustPolicy` when `trust-policy` is announced. The plugin artifact format is not part of this spec in v1; a caller takes plugin references from its configuration.

### display

**Guarantees.** A graphical screen in the sandbox that a caller reaches as VNC over WebSocket on guest port 6080. Programs started in the sandbox open on `DISPLAY=:1`.

**Enables.** Needs `plugins` and `node-api`. The caller turns the screen on by listing the implementation's display plugin (its reference comes from configuration) in `sandbox.garam.sh/plugins`, then exposes port 6080 through the node API and connects a WebSocket VNC client to the port proxy.

**Without it.** No screen is guaranteed. Port 6080 may serve nothing.

**Known implementations.** mvmd's `display` plugin runs Xvfb, a window manager, x11vnc on the guest's loopback with no password, and websockify on port 6080. Only the node API's port proxy reaches it. Debian and Ubuntu bases only.

### grow-disk

**Guarantees.** A Sandbox's root disk can grow while it keeps its data. When the Sandbox's next Pod has a larger `ephemeral-storage` limit than the kept disk, the disk and its filesystem grow to it. A disk never shrinks; a smaller limit is refused.

**Enables.** No new name. It changes what a larger `ephemeral-storage` limit does to a kept disk.

**Without it.** A caller treats the root disk size as fixed for the life of its data.

**Known implementations.** None yet. mvmd's root disk never grows, so mvmd does not announce `grow-disk/v1`.

### egress

**Guarantees.** All traffic out of the sandbox goes through an egress gateway that allows only the hosts and routes the Sandbox's `EgressPolicy` names. A credential is put in by the gateway, so the sandbox never holds it.

**Enables.**
- CRD `EgressPolicy` (`sandbox.garam.sh/v1alpha1`, namespaced): `spec.hosts` and `spec.routes`.
- CRD `EgressRoute` (`sandbox.garam.sh/v1alpha1`, cluster-scoped): a route's hosts, path prefix, its model API's models, limits, base path, key header and whether it may run tools of its own, and credential source, written by the cluster's administrator. A caller needs only `get`, `list` and `watch` on it.
- Pod annotation `sandbox.garam.sh/egress-policy`, naming the `EgressPolicy` of the Pod's namespace.
- Sandbox annotation `sandbox.garam.sh/principal`, an opaque string the gateway passes on when it asks a caller's token broker for an app connection's token.
- The placeholder `{sandbox-route:<name>}`, which the workload sends in place of a route's credential.

**Without it.** Egress control depends on the implementation; the caller cannot rely on any. The CRDs may not be installed and the annotations are ignored.

**Known implementations.** mvmd uses the sluice gateway. It passes TCP 80 and 443 and DNS through the gateway and drops other UDP, ICMP and IPv6. A Pod without a policy reaches no host. A model route's key is put in only at the gateway's LLM listener, whose address the operator configures. mvmd's placeholder today is `{mvmd-route:<name>}`.

### trust-policy

**Guarantees.** The implementation checks the signatures of images and plugins against the cluster's one `TrustPolicy`, named `default`, and refuses an unsigned or untrusted artifact when the policy requires a signature.

**Enables.**
- CRD `TrustPolicy` (`sandbox.garam.sh/v1alpha1`, cluster-scoped): cosign keys and keyless identities, Notation certificates and identities, `requireSignature`. The operator writes it; the implementation only reads it.

**Without it.** No signature is checked by the implementation.

**Known implementations.** mvmd checks images at Pod admission (and pins a signed tag to its digest) and plugins at pull. No policy means trust nothing and require nothing.

### multi-container

**Guarantees.** A Pod of the class may have several regular containers, init containers and sidecars, and is still one sandbox (one VM, for a VM runner). The Kubernetes meaning applies: init containers run one at a time, in order, each to success, before the regular containers start; a sidecar is an init container with `restartPolicy: Always`, which starts in its order and keeps running beside the regular containers; the regular containers start together. The Pod's containers share the sandbox's network, and share a volume only where the Pod says so. The **main container** is the container named by the Pod's annotation `kubectl.kubernetes.io/default-container`, or the Pod's first regular container when it is not set or names no regular container or sidecar of the Pod, as kubectl does.

**Enables.**
- The optional `container` query of the node API calls `exec`, `terminal`, and the file calls, and the problem `container-not-found` ([node-api.md](node-api.md#containers)).
- The optional `container` field of an entry of `sandbox.garam.sh/plugins`, which names the container that gets the plugin (default: the main container).
- `pods/exec` with a container name, as Kubernetes has it.
- With `suspend-memory`, `snapshot` and `template-restore`: all of the sandbox's containers are kept, snapshotted and restored together, and a template snapshot is keyed by all the container images.

**Without it.** The implementation refuses at admission a Pod with more than one regular container or with any init container (a sidecar included). A caller does not create one, and the Pod's only container is the main container.

**Known implementations.** mvmd announces `multi-container/v1` from its dev.12 release. It shares an `emptyDir` between the containers that mount it, announces image volumes (`volumes[].image`, read-only) with it, and ignores PVC, `configMap`, projected and CSI volumes. It records `images` in `suspend-snapshot`.

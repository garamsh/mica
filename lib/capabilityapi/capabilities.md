# Capabilities

How a Sandbox RuntimeClass says what it can do, what every Sandbox RuntimeClass does, and what each v1 capability guarantees.

## Contents

- [Announcement](#announcement)
- [Basic functions](#basic-functions)
- [v1 capabilities](#v1-capabilities)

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
- Until the spec is released as 1.0.0, a release candidate may change a v1 capability incompatibly without a new version. [CHANGELOG.md](CHANGELOG.md) names each such change.
- The spec's own semantic version is separate. A new capability, or a compatible change, is a minor version. A new version of a capability is a major version of the spec.
- The first release is 1.0.1. A release is tagged `lib/capabilityapi/v<version>` in MICA's repository. The tag `specs/sandbox-capabilities/v1.0.0`, made in the garam repository where this spec was kept before, is not a release of it, and an implementation does not use it: a rule that speaks of the release 1.0.0 means 1.0.1.

## Basic functions

Every Sandbox RuntimeClass serves these, with or without an announcement. They use only standard Kubernetes and agent-sandbox names.

- **Create.** A Sandbox whose `spec.podTemplate.spec.runtimeClassName` names the class runs one Pod in a sandbox. Without [`multi-container`](#multi-container) the Pod has exactly one container and no init container; the implementation refuses any other Pod at admission, and a caller does not create one.
- **Delete.** Deleting the Sandbox ends its Pod and deletes the sandbox and its disk.
- **Stop and start.** `spec.operatingMode: Suspended` ends the Pod; `Running` starts a new one. Whether the disk or memory survives a stop is not guaranteed here. [`suspend-memory`](#suspend-memory) guarantees it.
- **Exec.** `pods/exec` (CRI exec) runs a command in the sandbox.
- **Root disk size.** The sandbox's root disk is sized from the containers' `ephemeral-storage` limits: with one container, its limit. Without a limit the implementation may use the request or its default.
- **Capacity.** An implementation MAY refuse a Sandbox create at admission when its capacity is full. The caller treats that refusal as retry-later.

Egress control is not a basic function. Without the [`egress`](#egress) capability, whether and how the sandbox's outbound traffic is controlled depends on the implementation.

### What an implementation may refuse

An implementation MAY refuse a Pod, at its admission or when its sandbox is created, that:

- refers to a Secret (a `secretKeyRef` or `envFrom` secret, a `secret` volume, a projected `secret` source);
- has a `hostPath` volume;
- has a liveness, readiness or startup probe.

For other Pod volumes an implementation MUST either refuse the Pod or ignore the volume, and MUST say in its documentation which it does for each volume type. A caller MUST NOT rely on a Pod volume being mounted in v1, but for what a capability says is mounted ([`claim-volume`](#claim-volume)).

Known implementations: MICA refuses secret references, `hostPath` volumes and probes, and on its classes `hostNetwork`, `hostPID`, `hostIPC` and privileged containers. It mounts an `emptyDir`, shared between the Pod's containers (a disk `emptyDir` is a directory on the VM's root disk, with a project quota at its `sizeLimit`, counted into the root disk size; `medium: Memory` is guest memory), image volumes read-only, and claims as [`claim-volume`](#claim-volume) says. It refuses a Pod that mounts a `configMap`, projected, CSI or other volume when the sandbox is created, but for the service account token, which it leaves out. It sizes the root disk from every container's `ephemeral-storage` limit or request, 16 GiB for a container with neither, and each disk `emptyDir`'s `sizeLimit`. It admits several containers, init containers and sidecars (see [multi-container](#multi-container)). It sets no limit on the count of Sandboxes; a cluster limits them with a `ResourceQuota` on `count/sandboxes.agents.x-k8s.io`.

## v1 capabilities

Each section says what v1 guarantees, what it enables, and what happens when it is not announced. Names of annotations are in [annotations.md](annotations.md); the CRDs are in [lib/workspaceapi](../workspaceapi/); node API calls are in [node-api.md](node-api.md).

### node-api

**Guarantees.** The implementation serves the [node API v1](node-api.md) for each running Sandbox of the class, and reports where to reach it and whether the guest is ready.

**Enables.**
- Annotation `sandbox.garam.sh/node-endpoint` on the Sandbox, written by the implementation.
- Condition `sandbox.garam.sh/GuestReady` on the Sandbox, and the Pod annotation `sandbox.garam.sh/probes` that it reports on.
- Annotation `sandbox.garam.sh/exposed-ports` on the Sandbox, written by the implementation.
- All node API v1 calls: wake, pause, exec, terminal, file, files, files/search, ports, port proxy, prepare.

**Without it.** No endpoint annotation appears. The caller has only `pods/exec` and nothing else of the node API.

**Known implementations.** MICA serves all node API v1 calls. The name `restart` under the workspace prefix, and the action `sandbox.restart`, are reserved for a later call; in v1 a restart goes through the `plugins` annotations.

### node-wake

**Guarantees.** A Sandbox's sandbox can sleep while its Pod stays bound to the node, and wakes on the node, without a new Pod, when it is used. Sleep keeps memory and disk. The Pod is seen as running while it sleeps.

**Enables.**
- Condition `sandbox.garam.sh/Sleep` on the Sandbox while it sleeps.
- Pod annotation `sandbox.garam.sh/wake-ports`: node ports, of a range the operator sets, that wake the sandbox on a connection.
- With `node-api`: the `wake` and `pause` calls, and any node API call waking a sleeping sandbox first.

**Without it.** A sandbox never sleeps by itself. `pause` may still be served by `node-api`, but the caller cannot assume a sleep keeps memory, and no `Sleep` condition or wake port is served.

**Known implementations.** MICA pauses in memory (reason `Paused`), and after a set time moves the sleeper to the node's disk (reason `NodeSnapshot`). Both wake on the node. Idle sleep is the operator's setting.

### suspend-memory

**Guarantees.** `spec.operatingMode: Suspended` keeps the sandbox's memory and disk. The next Pod, after `Running`, resumes from where it stopped, on the same node. A Pod that holds a device, or differs from the suspended one in images, limits, programs or volumes, boots without the memory, and a Warning event says so. With `multi-container` this covers all of the sandbox's containers together: each one resumes where it stopped.

**Enables.**
- Annotation `sandbox.garam.sh/suspend-snapshot` on the Sandbox, written by the implementation while a suspend is held.
- The implementation adds a required node affinity to the Sandbox's `podTemplate`, so the next Pod lands on the same node, and takes it off after the restore.

**Without it.** `Suspended` stops the sandbox. Memory is lost, and the disk may be lost (basic functions).

**Known implementations.** MICA. A suspend that fails leaves the Pod running and records a Warning event `SuspendSnapshotFailed`. After three attempts, or at the end of the termination grace period, the Pod ends without its memory (event `SuspendMemoryNotKept`) and the next one boots. A Pod with a device ends without memory (event `SuspendMemoryNotKept`). If the node is lost, the suspend is lost; snapshots do not move between nodes.

### snapshot

**Guarantees.** A caller can take a named snapshot of a running Sandbox (memory and disk), list and delete it, and create a new Sandbox from it. With `multi-container` a snapshot holds all of the sandbox's containers together, and a Sandbox made from it resumes all of them.

A Sandbox whose Pod mounts a PersistentVolumeClaim ([`claim-volume`](#claim-volume)) has no snapshot, since a Sandbox made from it would write to the same claim beside the first: its `SandboxSnapshot` is `Ready` `False` with reason `ClaimMounted`.

Another exception is a Sandbox marked as holding an engine, by the annotation [`sandbox.garam.sh/engine-inside: "true"`](annotations.md#sandboxgaramshengine-inside-snapshot), whose sandbox may hold a login that is not to be copied:

- A `SandboxSnapshot` of it is accepted at create. The implementation takes no snapshot for it and sets `Ready` `False` with reason `EngineInside`, so it never becomes `Ready` `True`. Where another reason to fail holds too, such as `DeviceAttached`, `ClaimMounted` or `VMNotRunning`, it may name that one.
- The mark counts when the snapshot is taken, not when the `SandboxSnapshot` is created: one whose taking has not begun when the mark is set fails the same way.
- A snapshot that was `Ready` `True` before the mark stays as it is, and a Sandbox can be made from it. One already being taken when the mark is set may still become `Ready` `True`.
- The mark changes nothing else: the Sandbox's own sleep and suspend go on as before.

**Enables.**
- CRD `SandboxSnapshot` (`sandbox.garam.sh/v1alpha1`, namespaced). `spec.sandboxName` names a Sandbox of the same namespace and does not change. The implementation writes the status, with condition `Ready` and reasons `Taken`, `SnapshotFailed`, `DeviceAttached`, `ClaimMounted`, `EngineInside` or `VMNotRunning`. A failed snapshot is not tried again. The status's `node`, `handler`, `snapshotID`, digests, `images` and `limits` are opaque to a caller.
- Finalizer `sandbox.garam.sh/snapshot`, held until the stored snapshot is deleted.
- Annotation `sandbox.garam.sh/from-snapshot` on a new Sandbox, naming a ready SandboxSnapshot of its namespace. It cannot change after create.
- Annotation `sandbox.garam.sh/engine-inside` on the Sandbox, written by the caller or the implementation.

**Without it.** The CRD may not be installed. A caller does not create a `SandboxSnapshot` and does not set `from-snapshot`. The `engine-inside` annotation is ignored.

**Known implementations.** MICA stores a snapshot on the node that ran the Sandbox, and a Sandbox made from it runs on that node, under the same handler, images and limits. A Pod with a device has no snapshot (`DeviceAttached`), and a Pod that mounts a claim none (`ClaimMounted`). Moving snapshots between nodes is not built. MICA has `engine-inside` and `EngineInside` from v0.5.0-dev.1: its node agent marks a Sandbox before it merges a plugin that is an engine.

### template-restore

**Guarantees.** New Sandboxes of a marked `SandboxTemplate` start from a ready snapshot of the template rather than a boot. The snapshot is keyed by what it was made from, all the images of the template's Pod (every regular, init and sidecar container) among it; a Sandbox whose Pod differs in that boots instead. An implementation documents which Pods it makes no template of. The guest gets a new hostname and machine identity. A warm pool's Sandboxes wait without running and start fast when claimed. A template's snapshot holds no engine that a plugin brings, so that none is in a sandbox before its [mark](annotations.md#sandboxgaramshengine-inside-snapshot).

**Enables.**
- Annotation `sandbox.garam.sh/template-snapshot: "true"` on a `SandboxTemplate`.
- With `plugins`: annotation `sandbox.garam.sh/prebake` on the `SandboxTemplate`, the plugin sets to snapshot ahead.

**Without it.** Every Sandbox boots. The annotations are ignored.

**Known implementations.** MICA snapshots a template once per node, after its probes pass. Until the node holds the snapshot, a Sandbox boots. Its key covers the Pod's images, commands, environment, resources, volumes and security context among others. It makes no template of a Pod that mounts a claim, or takes an environment variable from a ConfigMap, a Secret, a resource field or most field references.

### plugins

**Guarantees.** A caller can add signed software layers to a running Sandbox, by reference, to one named container (default: the main container), and read each one's state. A plugin that needs a restart says so, and the caller can ask for one.

**Enables.**
- Annotation `sandbox.garam.sh/plugins` on a `SandboxTemplate` or a Sandbox; the Sandbox's list replaces the template's. An entry may name a `container`; without one it applies to the main container.
- Annotation `sandbox.garam.sh/plugins-status` and condition `sandbox.garam.sh/Plugins` on the Sandbox, written by the implementation.
- Annotations `sandbox.garam.sh/restart-requested` (caller) and `sandbox.garam.sh/restart-observed` (implementation).

**Without it.** The annotations are ignored. No plugin is applied and no status is written.

**Known implementations.** In MICA a plugin is an OCI artifact of MICA's own plugin format, built by `mica plugin build`, and pinned by a sha256 digest; an unpinned reference is `Failed` with `NotPinned`. Signatures are checked against the `TrustPolicy` when `trust-policy` is announced. The plugin artifact format is not part of this spec in v1; a caller takes plugin references from its configuration.

### display

**Guarantees.** A graphical screen in the sandbox that a caller reaches as VNC over WebSocket on guest port 6080. Programs started in the sandbox open on `DISPLAY=:1`.

**Enables.** Needs `plugins`; reaching the screen from outside the cluster needs `node-api`. The caller turns the screen on by listing the implementation's display plugin (its reference comes from configuration) in `sandbox.garam.sh/plugins`, then exposes port 6080 through the node API and connects a WebSocket VNC client to the port proxy.

**Without it.** No screen is guaranteed. Port 6080 may serve nothing.

**Known implementations.** MICA's `display` plugin runs Xvfb, a window manager, x11vnc on the guest's loopback with no password, and websockify on port 6080. Only the node API's port proxy reaches it. Debian and Ubuntu bases only.

### grow-disk

**Guarantees.** A Sandbox's root disk can grow while it keeps its data. When the Sandbox's next Pod has a larger `ephemeral-storage` limit than the kept disk, the disk and its filesystem grow to it. A disk never shrinks; a smaller limit is refused.

**Enables.** No new name. It changes what a larger `ephemeral-storage` limit does to a kept disk.

**Without it.** A caller treats the root disk size as fixed for the life of its data.

**Known implementations.** None yet. MICA's root disk never grows, so MICA does not announce `grow-disk/v1`.

### egress

**Guarantees.** All traffic out of the sandbox goes through an egress gateway that allows only what the Sandbox's `EgressPolicy` names. A credential is put in by the gateway, so the sandbox never holds it. A model provider's key is put in only at the gateway's LLM listener, for a policy that names the provider and a model the provider allows. An app connection's token is put in only on a request to a host that both the connection's entry of the policy and the caller's token broker name, whatever else the sandbox may reach.

**Enables.**
- CRD `ModelProvider` (`sandbox.garam.sh/v1alpha1`, cluster-scoped): a model API's host, base path, key header, allowed models, whether it may run tools of its own, and the Secret that holds its key, written by the cluster's administrator. A caller needs only `get`, `list` and `watch` on it.
- CRD `EgressPolicy` (`sandbox.garam.sh/v1alpha1`, namespaced), [internal](annotations.md#internal-kinds): `spec.hosts`, `spec.routes`, which names `ModelProvider`s, and `spec.connections`, each an app connection's name, hosts and path prefix. A host is a DNS name, or one IP address with its port (`192.0.2.7:7443`, `[2001:db8::7]:7443`). `spec.internet` needs [`internet-egress`](#internet-egress).
- Pod annotation `sandbox.garam.sh/egress-policy`, naming the `EgressPolicy` of the Pod's namespace.
- Sandbox annotation `sandbox.garam.sh/principal`, an opaque string the gateway passes on when it asks a caller's token broker for an app connection's token.
- The placeholder `{sandbox-route:<name>}`, which the workload sends in place of a provider's key or a connection's token.

Naming a `ModelProvider` in `routes` opens the LLM listener for it and nothing else: the provider's host is not added to what the sandbox reaches itself. That host may be an address of the cluster's own network, which the listener alone reaches.

**Without it.** Egress control depends on the implementation; the caller cannot rely on any. The CRDs may not be installed and the annotations are ignored.

**Known implementations.** MICA uses the sluice gateway. It sends every TCP connection of a sandbox to the gateway but port 25, which it drops, passes DNS, and drops other UDP, ICMP and IPv6. A Pod without a policy reaches no host. The operator configures the LLM listener's address.

### internet-egress

**Guarantees.** A Sandbox whose policy sets `internet: true` reaches every public address over TCP, on every port but 25, beside what `egress` allows it. No Sandbox of the class, whatever its policy, reaches an address of the list below, but by the two ways under it. The address checked is the one connected to: a name is resolved once, each address it answers is checked, and the connection is made to an address that passed. The name's text, an earlier answer and the sandbox's own resolver decide nothing. The rule holds for a connection made by a name and by a literal address, on every port.

| Refused | Ranges |
|---|---|
| This host | `0.0.0.0/8`, `127.0.0.0/8`, `::`, `::1` |
| Link-local, the metadata services among them | `169.254.0.0/16`, `fe80::/10` |
| Private | `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`, `fec0::/10` |
| Shared address space | `100.64.0.0/10` |
| Multicast, broadcast and reserved | `224.0.0.0/4`, `240.0.0.0/4`, `ff00::/8` |
| Special-purpose of IPv4 | `192.0.0.0/24`, `192.0.2.0/24`, `192.88.99.0/24`, `198.18.0.0/15`, `198.51.100.0/24`, `203.0.113.0/24`, `168.63.129.16/32` |
| IPv6 outside global unicast | Every address outside `2000::/3`, `64:ff9b:1::/48` among them, but those of `::ffff:0:0/96` and `64:ff9b::/96` that carry an IPv4 address not refused |
| Special-purpose of IPv6 | `2001::/23` (Teredo among it), `2001:db8::/32`, `2002::/16`, `3fff::/20` |
| IPv4 carried in IPv6 | `::ffff:0:0/96` and `64:ff9b::/96`, the two exceptions to the row on global unicast, when the IPv4 address they carry is refused |
| The cluster's own | The Service, Pod and node ranges the installation names, public ones among them |

Two ways lead to such an address, both the operator's to open:

- **A named destination.** The installation lists `<name>:<port>` or `<address>:<port>` destinations that may be internal. A Sandbox reaches one only where its policy's `hosts` names the same destination; a wildcard and `internet` do not name it. A host a policy names and the installation does not list stays refused where it resolves to such an address.
- **A model provider's host**, at the LLM listener alone.

Both ways open only the private ranges of the table and the ranges the installation names as its own. Neither opens an address of this host, link-local with the metadata services, multicast, broadcast and reserved, the node the gateway runs on, or another Sandbox, whatever name resolves to it. The one exception: an implementation MAY let a named destination that is the address and port of its own node API, on the node the gateway runs on, be reached. The installation's list and the policy's `hosts` both name it, as any named destination, and no other address or port of that node is opened by it.

UDP, ICMP and IPv6 out of the sandbox may be dropped whole, and DNS may be answered by the gateway. An implementation MAY open TCP 80 and 443 alone; its documentation then says so. It MUST NOT open a port on which it cannot hold the rule above, and MUST NOT announce the capability while the installation names no range of the cluster's own.

**Enables.**
- `EgressPolicy.spec.internet`.

**Without it.** A caller does not write `internet`, and each Sandbox reaches the hosts its policy names.

**Known implementations.** MICA announces it when the installation names its own ranges (`node.egressForbidden`).

### trust-policy

**Guarantees.** The implementation checks the signatures of images and plugins against the cluster's one `TrustPolicy`, named `default`, and refuses an unsigned or untrusted artifact when the policy requires a signature.

**Enables.**
- CRD `TrustPolicy` (`sandbox.garam.sh/v1alpha1`, cluster-scoped): cosign keys and keyless identities, Notation certificates and identities, `requireSignature`. The operator writes it; the implementation only reads it.

**Without it.** No signature is checked by the implementation.

**Known implementations.** MICA checks images at Pod admission (and pins a signed tag to its digest) and plugins at pull. No policy means trust nothing and require nothing.

### multi-container

**Guarantees.** A Pod of the class may have several regular containers, init containers and sidecars, and is still one sandbox (one VM, for a VM runner). The Kubernetes meaning applies: init containers run one at a time, in order, each to success, before the regular containers start; a sidecar is an init container with `restartPolicy: Always`, which starts in its order and keeps running beside the regular containers; the regular containers start together. The Pod's containers share the sandbox's network, and share a volume only where the Pod says so. The **main container** is the container named by the Pod's annotation `kubectl.kubernetes.io/default-container`, or the Pod's first regular container when it is not set or names no regular container or sidecar of the Pod, as kubectl does.

**Enables.**
- The optional `container` query of the node API calls `exec`, `terminal`, and the file calls, and the problem `container-not-found` ([node-api.md](node-api.md#containers)).
- The optional `container` field of an entry of `sandbox.garam.sh/plugins`, which names the container that gets the plugin (default: the main container).
- `pods/exec` with a container name, as Kubernetes has it.
- With `suspend-memory`, `snapshot` and `template-restore`: all of the sandbox's containers are kept, snapshotted and restored together, and a template snapshot is keyed by all the container images.

**Without it.** The implementation refuses at admission a Pod with more than one regular container or with any init container (a sidecar included). A caller does not create one, and the Pod's only container is the main container.

**Known implementations.** MICA announces `multi-container/v1`. It shares an `emptyDir` between the containers that mount it, and announces image volumes (`volumes[].image`, read-only) with it. It records `images` in `suspend-snapshot`.

### claim-volume

**Guarantees.** A PersistentVolumeClaim of volume mode `Filesystem`, whose access modes are `ReadWriteOnce` or `ReadWriteOncePod` alone, that a container mounts with `volumeMounts` is a disk of the sandbox, and its data outlives the Pod. `persistentVolumeClaim.readOnly`, `volumeDevices` and any other claim are refused when the sandbox is created. No snapshot and no template snapshot is taken of such a Pod.

**Enables.** No new name. It changes what a claim volume of a Pod does.

**Without it.** A caller does not rely on a claim being mounted.

**Known implementations.** MICA.

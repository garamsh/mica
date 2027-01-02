# Annotations, conditions and finalizers

Every name under `sandbox.garam.sh` that a caller sees, other than the [CRDs](../workspaceapi/). For each: the object it is on, who writes it, who reads it, its value, and the capability that enables it ([capabilities.md](capabilities.md)).

General rules:

- An implementation may act on an annotation whose capability it does not announce. A caller relies only on what is announced.
- A Pod annotation is set in the Sandbox's `spec.podTemplate.metadata.annotations` (or the SandboxTemplate's), so every Pod of the Sandbox carries it.
- A caller MUST NOT write an annotation this page says the implementation writes, and the implementation MUST NOT change one the caller writes.
- The implementation writes by a merge patch against the version it read, so it does not drop another writer's annotation or condition.
- The endpoint, the plugins' status and the conditions are taken off when the Sandbox's Pod leaves the node, unless the Pod is already running elsewhere. Every other annotation the implementation writes stays as its section says.

## Annotations

### `sandbox.garam.sh/capabilities`

- **On:** RuntimeClass. **Writes:** the implementation's installer or the operator. **Reads:** caller.
- **Value:** comma-separated `<name>/v<N>`, such as `node-api/v1,snapshot/v1`. Rules in [capabilities.md](capabilities.md#announcement).

### `sandbox.garam.sh/node-endpoint` (node-api)

- **On:** Sandbox. **Writes:** implementation. **Reads:** caller.
- **Value:** the node API's base URL for this Sandbox: an absolute `https` URL with host and port and no path, such as `https://10.0.0.12:7443`. The caller appends the [node API path](node-api.md#paths). The node API's TLS certificate names this host.
- Written once the Sandbox's Pod runs on a node; taken off when it leaves. The caller reads it again before each connection, since it changes when the Pod moves.

### `sandbox.garam.sh/exposed-ports` (node-api)

- **On:** Sandbox. **Writes:** implementation, at the node API's port expose and close calls. **Reads:** implementation; a caller may read it.
- **Value:** a JSON array of guest port numbers, lowest first, each once, such as `[5173,8080]`. Taken off when no port is left. It survives the implementation's restart and a new Pod of the same Sandbox.

### `sandbox.garam.sh/probes` (node-api)

- **On:** Pod. **Writes:** caller. **Reads:** implementation.
- **Value:** a JSON array of at most 8 probes the guest runs; their results make the `GuestReady` condition. Each probe:
  - `name`: 1 to 63 letters, digits, `-`, `_` and `.`, once per list.
  - exactly one of `exec` (`{"argv": [...]}`, exit code 0 passes), `tcp` (`{"port": N}`, a connection to the guest's loopback passes) or `httpGet` (`{"port": N, "path": "/..."}` with an optional `scheme` whose one value is `"http"`; a `path` of at most 2048 printable ASCII characters without spaces; a status 200 to 399 from the guest's loopback passes, no redirect followed).
  - optional `initialDelay` (default `0s`), `period` (default `10s`), `timeout` (default `1s`), durations as `"5s"`, at most `24h`, and `period` and `timeout` at least `1ms`; `successThreshold` (default 1) and `failureThreshold` (default 3).
- Example: `[{"name":"http","httpGet":{"port":8080,"path":"/healthz"},"period":"5s"}]`.
- A value that is not such a list refuses the Pod's container. Probes change only with a new Pod. A probe never restarts the sandbox.

### `sandbox.garam.sh/wake-ports` (node-wake)

- **On:** Pod. **Writes:** caller. **Reads:** implementation.
- **Value:** comma-separated `nodePort:guestPort` pairs, each port 1 to 65535, such as `30080:8080`. The node port is chosen from a range the operator sets; where one is outside it, no node port of the Pod wakes it. A connection to the node port on the Pod's node wakes the sandbox if it sleeps and is then passed to the guest port.
- If two Pods name the same node port, it stays with the Pod that has it while that Pod runs.

### `sandbox.garam.sh/suspend-snapshot` (suspend-memory)

- **On:** Sandbox. **Writes:** implementation, when a `Suspended` Sandbox's Pod ends with its memory kept. **Reads:** implementation; a caller may read it.
- **Value:** JSON `{"node", "handler", "snapshotId", "digest", "imageDigest", "images", "templateDigest", "termsBeforePin"}`; `images` is each container's name and image digest, which the next Pod's images must match by name (with `multi-container`; without it the one container's `imageDigest` is the whole). The value and each field are opaque to a caller; only its presence means something: the next Pod resumes from it if it still matches. Where it does not, the Pod boots without it, a `SuspendSnapshotDiscarded` event is recorded and the annotation stays for the Sandbox's owner to clear. The implementation takes it off after the restore, when the suspend did not finish, and when the `podTemplate` changed.

### `sandbox.garam.sh/suspend-released` (suspend-memory)

- **On:** Sandbox. **Writes:** implementation, when it takes a `suspend-snapshot` off because the `podTemplate` changed. **Reads:** implementation.
- **Value:** JSON `{"node", "snapshotId"}`, opaque to a caller. While it is there and `suspend-snapshot` is not, the Sandbox's Pod boots anew, also where `from-snapshot` is set. The implementation takes it off after a later restore of the Sandbox's memory.

### `sandbox.garam.sh/from-snapshot` (snapshot)

- **On:** Sandbox, at create. **Writes:** caller. **Reads:** implementation.
- **Value:** the name of a ready `SandboxSnapshot` in the Sandbox's own namespace, never a namespace and name. A value that names none, or a change after create, is refused at admission. A [`suspend-released`](#sandboxgaramshsuspend-released-suspend-memory) Sandbox boots anew instead.

### `sandbox.garam.sh/engine-inside` (snapshot)

An *engine* is an agent program that a person signs in to. The login stays in the sandbox's disk and memory, also after the engine is removed, and this mark keeps it from being copied by a snapshot ([snapshot](capabilities.md#snapshot)).

- **On:** Sandbox, in its own `metadata.annotations`. **Writes:** caller or implementation. **Reads:** implementation; a caller may read it.
- **Value:** `"true"`, its one value. A create or update that gives it any other value is refused at admission.
- **When:** at create or on any later update.
- **Never taken off.** An update that removes it, or changes its value, on a Sandbox that has `"true"` is refused at admission.
- **A caller that writes a whole Sandbox** (an update that replaces it) MUST keep the annotation as it read it, also when it did not write it: leaving it out is refused. A patch that does not name it leaves it. A caller that owns it by server-side apply keeps naming it.
- **Who sets it.** A caller MUST set it on a Sandbox whose image holds an engine, and SHOULD do so at create. An implementation that puts an engine into a sandbox, such as by a plugin it knows to be one, MUST set it first, and MUST NOT put the engine in while it cannot set it.
- It says what the caller and the implementation know. An engine that a person installs inside the sandbox by themselves does not mark it, and a snapshot then holds its login.

### `sandbox.garam.sh/template-snapshot` (template-restore)

- **On:** SandboxTemplate. **Writes:** caller or operator. **Reads:** implementation.
- **Value:** `"true"` turns it on. Any other value, or none, boots each Sandbox.

### `sandbox.garam.sh/prebake` (template-restore with plugins)

- **On:** SandboxTemplate. **Writes:** caller or operator. **Reads:** implementation.
- **Value:** a JSON array of at most 16 arrays, each a set of names from the template's `plugins` list, such as `[["docker"],["docker","display"]]`. Each name is in the template's list, and the template has `template-snapshot: "true"`. Each set is snapshotted ahead with those of its plugins applied that start services, are no [engine](#sandboxgaramshengine-inside-snapshot) and need no nested virtualization or GPU. The others are applied after a restore.

### `sandbox.garam.sh/plugins` (plugins)

- **On:** SandboxTemplate or Sandbox; the Sandbox's value, when set, replaces the template's. **Writes:** caller. **Reads:** implementation.
- **Value:** a JSON array of at most 32 entries `{"name", "ref", "options", "enabled", "devices"}`:
  - `name`: 1 to 63 letters, digits, `_`, `.` and `-`, once per list, whatever the container.
  - `ref`: an OCI reference pinned by digest, `<repository>@sha256:<hex>`. An empty one makes the list invalid; one without a digest sets that plugin `Failed` with `NotPinned`.
  - `container` (needs `multi-container`): the name of a regular container or sidecar of the Pod that gets the plugin. Default: the main container, named by the Pod's `kubectl.kubernetes.io/default-container` annotation, else the Pod's first regular container. A name the Pod does not hold sets that plugin `Failed` with `ApplyFailed`.
  - `options`: any JSON, the caller's own record; the implementation does not read it.
  - `enabled`: default `true`. `false` keeps the entry and detaches the plugin.
  - `devices`: optional, each device kind to its settings, a JSON object; at most 16 in a list. What a device is, is not part of this spec.
- Unknown fields make the list invalid. An invalid list sets `Plugins` to `False` with reason `PluginsInvalid` and changes nothing.

### `sandbox.garam.sh/plugins-status` (plugins)

- **On:** Sandbox. **Writes:** implementation. **Reads:** caller.
- **Value:** a JSON array, one entry per plugin in the list's order: `{"name", "digest", "state", "reason", "message", "since"}`. `digest` and `message` may be absent. `since` is an RFC 3339 time, kept while the entry does not change.
- `state` is one of `Pulling`, `Applied`, `Disabled`, `RestartRequired`, `Failed`. `reason` is a CamelCase word; v1 names `Pulling`, `WaitingForVM`, `Applied`, `Disabled`, `AgentLacksPlugins`, `NeedsHardware`, `NotPinned`, `PullFailed`, `NotAPlugin`, `Untrusted`, `TrustPolicyUnreadable`, `NeedsMemory`, `AttachFailed`, `BaseMismatch`, `ApplyFailed`, `HardwareUnsupported`, and for a plugin with devices `DeviceStarting` (`Applied`), `DeviceRefused` and `DeviceFailed` (`Failed`) and `AgentLacksDrivers` (`RestartRequired`). A caller treats an unknown reason as its state says.

### `sandbox.garam.sh/restart-requested` (plugins)

- **On:** Sandbox. **Writes:** caller. **Reads:** implementation.
- **Value:** any non-empty string. A new value asks for one restart of the sandbox, keeping its root disk, so that plugins in `RestartRequired` can apply. The same value again asks nothing.

### `sandbox.garam.sh/restart-observed` (plugins)

- **On:** Sandbox. **Writes:** implementation. **Reads:** caller.
- **Value:** the `restart-requested` value the implementation last acted on. Equal values mean the restart is done.

### `sandbox.garam.sh/egress-policy` (egress)

- **On:** Pod. **Writes:** caller. **Reads:** implementation.
- **Value:** the name of an `EgressPolicy` in the Pod's namespace. A Pod without it, or naming one its namespace does not hold, reaches no host through the gateway.

### `sandbox.garam.sh/principal` (egress)

- **On:** Sandbox. **Writes:** caller, usually at create. **Reads:** implementation.
- **Value:** an opaque string. The implementation does not read meaning into it; its gateway passes it to the caller's token broker when it asks for the token of one of the policy's `connections`, and the broker compares it with its own record. Read again at least every 30 seconds, so a later change is seen.

### `sandbox.garam.sh/internal`

- **On:** CustomResourceDefinition. **Writes:** this spec. **Reads:** people and tools.
- **Value:** `"true"`: the kind is [internal](#internal-kinds).

## Internal kinds

`EgressPolicy` and `SandboxSnapshot` are internal: a program that makes Sandboxes writes and deletes their objects, and a person writes none. `EgressPolicy`'s CRD carries `sandbox.garam.sh/internal: "true"` and says so in its description. A cluster's administrator writes `ModelProvider` and, where they want one, `TrustPolicy`.

## Container sockets

A container that runs in no VM is not a Sandbox and takes no capability. Where the installation turns container sockets on, such a Pod takes its socket to the egress gateway by an ephemeral volume of the CSI driver `gateway-socket.sandbox.garam.sh`, whose attribute `egressPolicy` names an `EgressPolicy` of the Pod's namespace.

## Conditions

Conditions are on the Sandbox's `status.conditions`, standard `metav1.Condition`. A caller reads `status` and `reason`; `message` is for people.

| Type | Capability | Values |
|---|---|---|
| `sandbox.garam.sh/GuestReady` | node-api | `True` `GuestReady`: the guest agent answered and every probe passes. `Unknown` `GuestAgentNotAnswered` or `ProbePending`. `False` `ProbeFailing`, `VMNotRunning` or `VMGone`. While the VM is on the node's disk it stays as it was. |
| `sandbox.garam.sh/Sleep` | node-wake | `True` while the sandbox sleeps, reason `Paused` (in memory) or `NodeSnapshot` (on the node's disk); `lastTransitionTime` is when it fell asleep. Absent while it runs. |
| `sandbox.garam.sh/Plugins` | plugins | `True` `PluginsApplied` when every enabled plugin is applied and its devices are up. Otherwise the reason of the first that is not, `Unknown` while it is pulled or a device starts, else `False`; `False` `PluginsInvalid` for a list that is not valid. Absent without a list. |

## Finalizer

| Name | On | Capability | Meaning |
|---|---|---|---|
| `sandbox.garam.sh/snapshot` | SandboxSnapshot | snapshot | Held until the node that holds the snapshot has deleted it. Taken off by the implementation, also when that node is gone. |

## RBAC a caller needs

| What | Group | Resources and verbs |
|---|---|---|
| Read the announcement | `node.k8s.io` | `runtimeclasses`: `get`, `list`, `watch` |
| Make Sandboxes | `agents.x-k8s.io`, `extensions.agents.x-k8s.io` | the agent-sandbox resources it uses |
| Node API | `agents.x-k8s.io` | `sandboxes/<subresource>` as [node-api.md](node-api.md#authorization) says; bind the ClusterRole `sandbox-node-api` |
| snapshot | `sandbox.garam.sh` | `sandboxsnapshots`: what it uses |
| egress | `sandbox.garam.sh` | `egresspolicies`: what it uses; `modelproviders`: `get`, `list`, `watch` only |
| trust-policy | `sandbox.garam.sh` | `trustpolicies`: `get` to read; writing only where the operator grants it |

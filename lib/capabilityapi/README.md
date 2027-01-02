# capabilityapi

MICA's specification of the sandbox capabilities: how a Kubernetes cluster announces what its sandbox runtime can do, the names a caller uses for each of those things, and the workspace node API. It is small, runner-neutral and versioned.

Spec version: **1.0.0-rc.11**. See [CHANGELOG.md](CHANGELOG.md).

## Callers and runners

The caller and the VM runner are fully separate. A caller talks to a runner only through this spec: the capabilities a RuntimeClass announces, the `sandbox.garam.sh` annotations and resources, and the node API. A runner is one implementation of it, and others (Kata, gVisor, a plain Pod) can implement it later. The names are under `sandbox.garam.sh`.

The spec was kept in the garam repository before; its history came here with it.

## Words

- **Sandbox**: a kubernetes-sigs/agent-sandbox `Sandbox` (`agents.x-k8s.io/v1beta1`), with its `SandboxTemplate`, `SandboxWarmPool` and `SandboxClaim`.
- **Sandbox RuntimeClass**: a `RuntimeClass` whose handler runs Sandboxes for an implementation.
- **Implementation**: the software on the cluster that runs a Sandbox RuntimeClass.
- **Caller**: a program, or the control plane, that creates Sandboxes and calls the node API. The spec knows no particular caller.
- **Node API**: the HTTPS API an implementation serves next to the Kubernetes API, per Sandbox.

The words MUST, MUST NOT, SHOULD and MAY are used as RFC 2119 defines them.

## Files

| File | What it holds |
|---|---|
| [capabilities.md](capabilities.md) | How capabilities are announced, the basic functions, and each v1 capability |
| [annotations.md](annotations.md) | Every `sandbox.garam.sh` annotation, condition and finalizer: who writes it, who reads it, its value |
| [../workspaceapi/](../workspaceapi/) | The `sandbox.garam.sh/v1alpha1` CRDs, kept with their Go types |
| [node-api.md](node-api.md), [openapi.yaml](openapi.yaml) | The workspace node API v1 |
| [conformance.md](conformance.md) | Checkable statements an implementation must pass |
| [CHANGELOG.md](CHANGELOG.md) | Spec versions |
| [AGENTS.md](AGENTS.md) | Rules for editing this spec |

## Scope

In: names and behaviour a caller sees. Out: how an implementation runs, and every cluster-operation name, such as node labels and taints, internal ConfigMaps and RuntimeClass names. A caller picks a RuntimeClass from its configuration or by the capabilities it announces, never by a hard-coded name.

## Versions

The spec has its own semantic version, separate from any caller or implementation. Each capability has its own version, `v<N>`, which goes up only on an incompatible change. Details are in [capabilities.md](capabilities.md#versions) and [AGENTS.md](AGENTS.md).

## Known implementations

- **MICA**, this repository, which was mvmd. Each capability section says how far it goes today. From its dev.11 release mvmd used the names here.

# ADR 0126: The containerd shim forwards each Task API call to the node agent over a versioned gRPC shim API on a Unix socket, and one RuntimeClass per VMM names a handler of its own

> Status: accepted; item 4, that a sandbox's create makes the Pod's VM, amended by [ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) item 3, under which the Pod's one container is its VM
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) items 1 and 3 make a workspace's isolation a `RuntimeClass` whose handler is MICA's own containerd shim v2, `mica-light` for Firecracker and `mica-computer` for Cloud Hypervisor, and its Consequences keep the shim thin, talking to the node agent over a socket, because Talos takes it as a system extension that changes only with a node's schematic. The VMM runs in its Pod's cgroup so kubelet accounts its memory. garamsh/mica#1084 asks for the shim, the socket's contract in `lib/shimapi` with the server in garamsh/mica#1085, and the two RuntimeClasses. What this ADR leaves open is how the shim and the node agent divide the work, how a shim learns which VMM a Pod asked for, and how the two stay compatible across the upgrade window of [ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 6.

## Decision

1. **The shim forwards and decides nothing.** Each containerd Task API call it serves becomes one shim API request to the node agent on its node, and the node agent's answer becomes the call's answer. The shim keeps no record of containers or processes, starts no VMM and copies no stream; containerd's shim library and the forwarding are all it holds, so a change to how a VM is run changes the node agent and not the Talos extension.
2. **The shim API is gRPC on a Unix socket, versioned, in `lib/shimapi`.** Version `v1alpha1`: `Info`, `Create`, `Start`, `Exec`, `Kill`, `Wait`, `State` and `Delete`, each naming a container by containerd's id and a process by an exec id, empty for the container's own. The node agent serves it at `/run/mica/node/shim.sock`. The socket's filesystem permissions are its authentication, as the runtime API's are ([ADR 0004](./0004-the-runtime-api-is-grpc-on-a-unix-socket-with-committed-generated-code.md)): only root, which containerd runs the shim as, reaches it. [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md)'s authentication is the node API's, which callers reach over the network, and does not apply to this socket.
3. **One containerd runtime handler per RuntimeClass, named as it is.** `mica-light` and `mica-computer` are both handlers of runtime type `io.containerd.mica.v2`, the one binary `containerd-shim-mica-v2`, and each handler's options name a JSON file of the shim's whose `runtimeHandler` is that name. The shim passes the name in every create, and the node agent chooses the VMM by it: Firecracker for `mica-light`, Cloud Hypervisor for `mica-computer`. The handler is what kubelet resolves from the Pod's `runtimeClassName`, so a Pod cannot claim another VMM by an annotation it sets itself.
4. **A create carries the bundle as containerd made it.** The OCI specification whole, so the node agent reads what it needs without the shim knowing; whether the container is its Pod's sandbox or a container of it, from the CRI plugin's `io.kubernetes.cri.container-type` and `io.kubernetes.cri.sandbox-id` annotations, an unannotated one being a sandbox of its own; and the Pod's cgroup, the specification's `linux.cgroupsPath` as written, in the systemd or cgroupfs form containerd's cgroup driver gives. Creating a sandbox creates the Pod's VM, and the node agent starts its VMM in that cgroup; a container of the Pod runs inside its sandbox's VM.
5. **Streams go by path.** The shim passes the host paths containerd opened for a process's stdin, stdout and stderr, and whether it has a terminal; the node agent opens them and relays the guest's streams, so the shim copies no byte (item 1).
6. **The RuntimeClasses set overhead and scheduling.** `overhead.podFixed` covers what runs beside the guest's memory in the Pod's cgroup: `mica-light` 100m CPU and 64Mi memory for the VMM and its supervisor, `mica-computer` 250m and 128Mi, which adds a `virtiofsd` for the writable directory. These are first values, above the VMMs' own footprint, and are replaced by the figures mica-bench (garamsh/mica#1081) measures on the test cluster. `scheduling.nodeSelector` is `mica.garam.sh/node: "true"`, the label the operator puts on nodes that carry the shim, which the node agent's DaemonSet selects too (garamsh/mica#1112), so a Pod of either class lands only where its handler exists.
7. **Compatibility.** Adding a call, a field or an enum value keeps the version; removing or renaming anything, or changing what a call means, is a new version beside it. The shim asks `Info` when it connects and refuses a node agent that does not list the version it speaks. A node agent serves every shim API version a shim of the previous minor speaks, which is ADR 0120 item 6's window. A Task API call the shim API does not carry yet (pids, stats, pause, resume, a terminal resize, closing stdin, update, checkpoint) is added as a call of its own under this rule; until then the shim answers it as not implemented.

## Consequences

- `lib/shimapi` is an API module of its own that imports no other API, and the shim's unit imports only it, which `make lint-imports` checks.
- The contract has a conformance suite, `shimapitest`, and an in-memory reference, `shimapifake`; the node agent passes the same suite (`docs/convention/interfaces.md`).
- The node agent opens host paths containerd made and writes into the Pods' cgroups, so it runs privileged on the node with the host's `/run` and cgroup filesystem; ADR 0118 already places it there.
- A containerd configuration places the two handlers: on Talos in the system extension, elsewhere in the `mica-node` package (garamsh/mica#1113).

## Signs the decision was wrong

- The node agent's restarts or upgrades break running Pods because their streams depend on it, more than a relay in the shim would.
- A VMM choice needs more than the handler's name, so the per-handler file grows into a configuration of its own.
- The shim changes with most MICA releases despite item 1.

## Options considered

- **The shim runs the VM itself**, as Kata Containers' does. Puts the sleep depths, template restore and slot pool in a binary Talos updates only with the schematic; ADR 0118 rejected Kata's shim for owning the VMM's lifecycle.
- **One handler for both classes, the class chosen by a Pod annotation or by the node agent reading the Pod's `runtimeClassName` from the API server.** An annotation is the Pod author's to set, and a read at create puts the API server on every Pod's start path.
- **The shim relays the streams over the shim API.** Keeps the streams through a node agent restart, at the cost of a shim that copies every byte and holds per-process state, against item 1.
- **ttrpc, containerd's own transport, for the shim API.** The node agent serves gRPC already, and the shim API is ours, not containerd's.

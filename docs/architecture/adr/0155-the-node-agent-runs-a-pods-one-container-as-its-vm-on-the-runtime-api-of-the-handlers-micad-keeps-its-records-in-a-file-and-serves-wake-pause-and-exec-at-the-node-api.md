# ADR 0155: The node agent runs a Pod's one container as its VM on the runtime API of the handler's micad, keeps its records in a file, and serves wake, pause and exec at the node API

> Status: superseded by ADR-0193 (accepted, [decision on garamsh/mica#1085](https://github.com/garamsh/mica/issues/1085#issuecomment-7806884011), 2026-12-17)
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0126](0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) has the shim forward every Task API call to the node agent and leaves to the node agent how a Pod becomes a VM; garamsh/mica#1085 asks for that node agent. The node runs micad, whose runtime API models Machines and not Pods or containers ([runtime-api.md](../runtime-api.md)): a Machine is made from an image already on the node, named by digest, and its driver is the node's, not the request's. A CRI sandbox is the Pod's pause container, whose spec names no workload image, and containerd gives a container's image as the reference the Pod named and its unpacked layers, not as a digest micad holds. The node API of [ADR 0125](0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) acts on a Sandbox by its namespace and name, which the node must resolve to a VM without asking the API server on each call.

## Decision

1. **The node agent is `mica-node`, a program of `host/`.** It serves the shim API on `/run/mica/node/shim.sock` and keeps its core in `host/internal/node`. It does not run orch's enrollment, the signer or the host API; those stay `mica-hostd`'s.
2. **One micad per handler.** The node agent is given, per containerd runtime handler it serves, the runtime API socket of the micad that runs that handler's VMM (`--runtime mica-light=<socket>`, repeated). A create under a handler the node does not serve is `FAILED_PRECONDITION`. The VMM is chosen by which micad is asked, since the runtime API takes no driver per Machine.
3. **A sandbox is a record; the Pod's one container is its VM.** Creating a sandbox records the Pod (the CRI plugin's `sandbox-namespace`, `sandbox-name` and `sandbox-uid` annotations) and starts nothing; its process is the node agent's own and ends when a signal ends it. Creating a container of the Pod pulls its image and creates a Machine named by the container's id, whose entrypoint is the spec's `process` (args as `command`, env, cwd, `uid:gid` as user); starting it starts the Machine. A Pod runs one container: a second is `FAILED_PRECONDITION`. The image is the CRI plugin's `io.kubernetes.cri.image-name` annotation, which must be pinned by a sha256 digest (a tag before it is dropped); a reference by tag alone is `FAILED_PRECONDITION`, naming it.
4. **Processes and their exits.** A container's process is its VM: SIGKILL stops the Machine at once, any other signal stops it with a 30-second grace, and the exit is 128 plus the signal. A VM seen stopped by itself is exit 0 and one seen faulted or gone is exit 255, since the runtime API reports no workload exit code; the VM is looked at once a second. An exec is a runtime API exec in the container's VM, on a terminal when the process asks for one; its exit is its exit code, 128 plus its terminating signal, 127 when it did not start, and 137 when the VM stopped under it. A sandbox runs no exec. Its streams are relayed between the stdio paths and the runtime API, and the bytes relayed are recorded so none are written twice.
5. **A VM that sleeps is answered running**, and starting an exec in it resumes it first ([ADR 0118](0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2).
6. **The records are one JSON file**, `/var/lib/mica-node/state.json` by default, written whole and atomically after each change. The VMs are micad's, so they outlive the node agent's process; a node agent started on the same file answers the shim as the last one did, watches its running VMs again and relays its running execs from where they stopped.
7. **The node API resolves a Sandbox to the Pod of the same namespace and name**, which is how agent-sandbox names a Sandbox's Pod, from the records of item 3, without asking the API server. Its calls are `lib/nodeapi`'s: `POST /v1/namespaces/{namespace}/sandboxes/{name}/wake`, `/pause` and `/exec`, each with its one action of ADR 0125 item 6. Wake resumes a paused VM, pause pauses a running one, and exec runs a command after waking the VM and answers its output as one JSON event per line (`application/x-ndjson`), the last carrying the exit. Every call is authenticated and then authorized before the Sandbox is looked up, so a caller not allowed the action is refused whether or not the node runs the Sandbox. The problems beyond ADR 0125 item 9's three are `invalid-request` 400, `sandbox-not-found` 404, `sandbox-not-running` 409, `runtime-unavailable` 503 with `Retry-After` and `runtime-failed` 502.

## Consequences

- `host/` imports `lib/shimapi/` and `lib/nodeapi/`, which `layers.go` allows: the node agent serves both over the runtime API.
- The shim API conformance suite's Exec scenario execs in a sandbox, which item 3 refuses; the node agent runs the other scenarios and checks the exec steps in a container (garamsh/mica#1085's follow-up moves the scenario to a container).
- A Pod's image must be pinned by digest. An admission policy or the image webhook (garamsh/mica#1072) can pin it; until then a Pod that names a tag does not start.
- The VMM does not yet run in the Pod's cgroup, since the runtime API takes no cgroup; the cgroup path is recorded for the change that adds it.
- The node API is not yet served: its authentication and authorization by ADR 0125 items 2 to 10, the endpoint annotation, files, the terminal and the `GuestReady` condition are garamsh/mica#1085's next part.

## Signs the decision was wrong

- Workspaces need a second container in their Pod (a sidecar), which item 3 refuses.
- Containers report exit 0 when their workload failed, because item 4 has no workload exit code to give.
- A node agent restart loses or repeats an exec's output in a terminal session.

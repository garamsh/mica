# Shim API

What containerd's shim for mvmd, `containerd-shim-mvmd-v2`, asks the node agent on its node, the rules every call follows, and the version this contract carries ([ADR 0126](./adr/0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md)). The encoding is `lib/shimapi/proto/mvmd/shim/v1alpha1/shim.proto`; a requirement's `[SA-<n>]` tag is what `lib/shimapi/conformance.md` maps to the scenario that checks it.

## Scope and version

- **The shim forwards; the node agent decides.** Each Task API call the shim serves is one request here, and its answer is the call's. The shim keeps no record and runs no VM (ADR 0126 item 1).
- **Version `v1alpha1`**, a gRPC service on the node agent's Unix socket `/run/mvmd/node/shim.sock`, reachable by root alone; the socket's permissions are the authentication (ADR 0126 item 2).
- **[SA-1] Versions in service.** `Info` answers every version the node agent serves, and the shim refuses one that does not list its own. Adding a call, a field or an enum value keeps the version; removing or renaming anything, or changing what a call means, is a new version. A node agent serves every version a shim of the previous minor speaks (ADR 0126 item 7). `InfoRequest` carries the shim's release and `InfoResponse` the node agent's; the node agent answers a shim more than one minor apart `FAILED_PRECONDITION`, and the shim refuses such a node agent, an unstamped side not checked ([ADR 0188](./adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md) item 3).

## Calls

A container is named by containerd's id, `^[A-Za-z0-9]+([._-][A-Za-z0-9]+)*$` and at most 76 bytes; a process of it by an exec id of the same form, empty for the container's own process.

- **[SA-2] Create** holds a new container, created and not started, and answers its pid. It carries the bundle directory (absolute), the kind (`SANDBOX` or `CONTAINER`), the sandbox it belongs to (a sandbox names itself), the containerd runtime handler, the Pod's cgroup as the bundle's `linux.cgroupsPath` states it, the bundle's `config.json` whole, the root filesystem mounts and the stdio paths. The node agent chooses the VMM by the handler (`mvmd-light` Firecracker, `mvmd-computer` Cloud Hypervisor) (ADR 0126 item 3), keeps a sandbox as a record whose VM is the Pod's one Pod-form Machine, made at the sandbox's create and started at its start, and makes each of the Pod's containers a container of that Machine at the container's create ([ADR 0193](./adr/0193-a-pod-is-one-vm-that-runs-its-containers-each-in-a-root-of-its-own-over-its-images-read-only-disk-and-the-runtime-api-holds-a-pod-form-machines-containers-superseding-adr-0155.md); before it, the Pod's one container was the VM, [ADR 0155](./adr/0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-mvmd-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) item 3, amending ADR 0126 item 4), its VMM in the container's own cgroup below the Pod's ([ADR 0160](./adr/0160-a-machine-may-name-a-cgroup-its-vmm-and-supervisor-run-below-and-records-its-entrypoints-end-and-the-node-agent-answers-a-containers-exit-and-output-from-them-amending-adr-0155-item-4.md) item 4).
- **[SA-3] Start** runs a created process and answers its pid: the container's own, or a registered exec process once its container runs.
- **[SA-4] Exec** registers a process in a running container, from the OCI process object as JSON and its stdio paths; Start runs it.
- **[SA-5] Kill** delivers a signal to a created or running process; `all` also delivers it to every exec process of the container. A process a signal ends exits with 128 plus the signal.
- **[SA-6] Wait** answers once the process has exited, with its exit status and time.
- **[SA-7] State** answers a process's status (`CREATED`, `RUNNING`, `STOPPED`, `PAUSED`), pid, exit once stopped, stdio and the container's bundle. A VM that sleeps under its Pod is answered `RUNNING` ([ADR 0118](./adr/0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2).
- **[SA-8] Delete** removes a process that is not running and answers its pid and exit; a container goes with its exec processes, and a sandbox only once no container names it.
- **[SA-9] Streams go by path.** The node agent opens the stdio paths containerd made and relays the guest's streams (ADR 0126 item 5). An exec's input ends when the last writer of its stdin FIFO closes it, which the node agent relays to the guest; containerd's CRI plugin closes its end of the FIFO before it asks the shim to close stdin, as at the end of `kubectl exec -i`, so the shim's not-implemented answer to that call costs containerd a logged error and the exec nothing. Closing stdin becomes a call of its own only for a client that asks it of a FIFO it keeps open.

## Outcomes

- **[SA-10]** A request that breaks a rule above (a malformed id, a relative bundle, no kind, a sandbox naming another, no handler or spec, an exec without an id or process, a signal outside 1 to 64) is `INVALID_ARGUMENT` and changes nothing. The Go client refuses it before sending.
- **[SA-11]** An unknown container or process is `NOT_FOUND`, and so is a kill of a process that has exited.
- **[SA-12]** A create or exec of an id held is `ALREADY_EXISTS`.
- **[SA-13]** A call the state does not allow is `FAILED_PRECONDITION`: a container whose sandbox is not held, a start of a process that is not created, an exec in a container that does not run, a delete of a running process or of a sandbox a container still names, a create of a container whose Sandbox names a suspend snapshot the node cannot restore it from (ADR 0187 item 6).
- **[SA-14]** A kill of a container's own process whose Sandbox is `Suspended` is `UNAVAILABLE` while its VM's snapshot cannot be taken or recorded, and the process keeps running (ADR 0187 item 4); so is one whose Sandbox is no longer `Suspended` while an earlier snapshot of its VM, which the VM outdates, cannot be taken off the Sandbox (item 8).

## Telemetry

The shim's traces ([ADR 0161](./adr/0161-every-program-of-mvmd-makes-its-metrics-and-spans-through-the-opentelemetry-sdk-of-lib-telemetry-serves-them-to-prometheus-and-pushes-them-over-otlp-only-when-the-otel-environment-names-an-exporter.md) and its note of 2026-12-17). They describe the shim, not this API: no call carries them but the W3C trace context, the conformance test does not check them and the version rule does not bind them. A name below changes only with this table, and `shim/internal/task`'s `TestTelemetry_ATaskCallIsTracedToTheNodeAgent` fails when the spans of a traced Task API call and this table differ.

- **No metrics.** The shim serves no `/metrics` and pushes no metric, whatever `OTEL_METRICS_EXPORTER` says: it is one short-lived process per Pod, and each shim API call it makes is measured where it is served, by the node agent's `rpc.server.call.duration` (workspace.md §The node agent's telemetry).
- **Spans over OTLP, off by default.** Spans are recorded and exported only when `OTEL_TRACES_EXPORTER` is `otlp` (or `console`) in the environment containerd starts the shim with, which is containerd's own; unset or `none`, the default, none is. The endpoint, protocol, headers and sampler are the OpenTelemetry specification's `OTEL_EXPORTER_OTLP_*` and `OTEL_TRACES_SAMPLER` variables, and the resource is `service.name` `containerd-shim-mvmd-v2` with the binary's version. What a shim holds is flushed when containerd's shim library shuts it down.
- **One trace from containerd to mvmd.** A Task API call continues the `traceparent` containerd sends in its ttrpc metadata; each shim API call within it sends its own to the node agent, whose server span continues it, and the node agent's runtime API calls carry it on to mvmd.

| Span | Kind | Scope | Attributes | What it is |
|---|---|---|---|---|
| `containerd.task.v3.Task/<Call>` | `server` | `github.com/containerd/otelttrpc` | `rpc.system` `ttrpc`, `rpc.service` `containerd.task.v3.Task`, `rpc.method`, `rpc.grpc.status_code` | Each Task API call containerd makes to the shim. |
| `mvmd.shim.v1alpha1.ShimService/<Call>` | `client` | `go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc` | `rpc.system.name` `grpc`, `rpc.method`, `rpc.response.status_code`, `server.address` (the node agent's socket) | Each shim API call the shim makes, `Info` at its connection among them, within the Task API call that made it. |

## Open questions

- The Task API calls this version does not carry (pids, stats, pause, resume, a terminal resize, closing stdin, update, checkpoint) are added as calls of their own under SA-1; until then the shim answers them as not implemented.

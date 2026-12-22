# ADR 0160: A Machine may name a cgroup its VMM and supervisor run below and records its entrypoint's end, and the node agent answers a container's exit and output from them, amending ADR 0155 item 4

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) runs a Pod's one container as a Machine and leaves three gaps the runtime API could not fill (garamsh/mica#1170): the VMM runs in micad's own cgroup parents, not in the Pod's cgroup that [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) item 4 has the shim pass and that the RuntimeClass overhead is sized for; a VM that stops by itself is answered as exit 0, since the Machine carries no exit of its workload; and the container's own stdout and stderr paths receive nothing. The runtime API names nothing of its client (RA-2), so the cgroup cannot be "the Pod's" in its terms, and a field added keeps the version and is a new release ([ADR 0156](./0156-the-runtime-api-numbers-its-requirements-has-releases-within-a-version-reported-by-runtime-info-and-retires-a-deprecated-element-only-in-a-new-version.md)).

## Decision

1. **Create Machine takes an optional `cgroup`**, in the two forms an OCI runtime specification's `linux.cgroupsPath` takes: a clean absolute path from the cgroup v2 root, or the systemd form `<slice>:<prefix>:<name>`, which is the scope `<prefix>-<name>.scope` under the slice's path. Any other text is rejected as invalid. Inspect reports it as given. It is release 2 of `v1alpha2` (RA-161).
2. **micad makes that cgroup at each start, below a parent that must exist**, and runs the supervisor in `supervisor` and the VMM, with the limits of [ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md), in `vmm` below it, since a cgroup that enables controllers for its children holds no process. The host path is recorded in the Machine's state directory, and the three are removed once the VMM has ended. A Machine with no cgroup keeps the node's parents. A restored Machine has none: the request of a restore takes only what it took before.
3. **A Machine records its entrypoint's end** (`entrypoint_end`, release 2, RA-162): the record the Guest Agent's console line gives when the VMM ends with no call asking it to ([ADR 0033](./0033-a-vmm-that-ends-on-its-own-moves-its-machine-to-stopped-with-the-reason.md)), found while micad runs or at its start, kept through a restart and cleared by the next start. An end a call caused (Stop, the fencing expiry, a lapsed fence) records none.
4. **The node agent passes the container's `linux.cgroupsPath` as the Machine's cgroup**, to a micad that reports release 2 or later; an older one gets none, and the node agent logs it. The VMM therefore runs in the container's own cgroup under the Pod's, where kubelet accounts it and the Pod's overhead bounds it, in place of ADR 0126 item 4's sandbox cgroup, since ADR 0155 makes the VM at the container's create.
5. **A container's exit is its entrypoint's** (amending ADR 0155 item 4): its exit code, 128 plus the signal that ended it, 127 when it did not start, and 255 when the Guest Agent ended under it, when no end is recorded (the VMM was killed or crashed, or another client stopped it) and when the VM is faulted or gone. A kill by the shim stays 128 plus its signal.
6. **The container's own output is relayed** from the exec record `entrypoint` (RA-119) to its stdout and stderr paths, by offset, the offset kept in the node agent's records as an exec's is, and the exit is answered once the relay has reached the record or five seconds have passed. The container's stdin is not relayed: the entrypoint has no input in the runtime API.

## Consequences

- The shim API conformance suite's Exec scenario runs in a container of a started sandbox, and the node agent passes the whole suite.
- A cgroup the client names lies under its control: a parent that is gone fails the start, and a parent without the cpu, memory and pids controllers for its children fails it too.
- `lib/runtimeapi` keeps `CgroupPath`, the form's reading, for its fake and for clients; the daemon reads the form in its domain.

## Signs the decision was wrong

- kubelet or systemd removes or moves the scope micad makes under a Pod's slice while the VMM runs.
- Containers whose workload succeeded report 255, because the Guest Agent's console line is lost more often than it is written.

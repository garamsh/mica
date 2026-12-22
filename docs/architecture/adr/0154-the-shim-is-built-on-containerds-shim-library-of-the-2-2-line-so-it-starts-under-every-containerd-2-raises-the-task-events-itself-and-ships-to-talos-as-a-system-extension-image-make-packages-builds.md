# ADR 0154: The shim is built on containerd's shim library of the 2.2 line so it starts under every containerd 2, raises the task events itself, and ships to Talos as a system extension image `make packages` builds

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0126](0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) fixes what the shim forwards and over what; garamsh/mica#1084 still asks for the binary containerd runs and for the Talos system extension that carries it, and the owner's decision of 2026-12-16 on that issue allows containerd's own modules (`containerd/v2`, `api`, `ttrpc`, `typeurl/v2`, `log`, Apache-2.0) in `shim/go.mod`. Three things that ADR leaves open decide how the binary behaves on a node. containerd 2.3 changed how containerd starts a shim (the bootstrap protocol: parameters on standard input in place of flags), and a shim built on the 2.3 or later library refuses to start under an older containerd, while containerd 2.3 and later still start a shim of the older protocol. containerd's CRI plugin learns that a container stopped from the `/tasks/exit` event the shim raises, not from the node agent. And `containerd-shim-mica-v2 delete`, which containerd runs when a shim process is gone, gets no handler options to find the node agent by.

## Decision

1. **The library is containerd 2.2's** (`github.com/containerd/containerd/v2` v2.2.x with `api` v1.10.x), whose `shim.Run` speaks the start protocol containerd 2.0 to 2.4 all accept, so one extension serves every Talos release that runs containerd 2 (Talos 1.9 and later). The shim moves to the bootstrap protocol of 2.3 once the oldest containerd it must start under is 2.3; until then a bump stays inside the 2.2 line.
2. **One shim process per Pod.** `start` names the process's socket for the Pod's sandbox, the CRI plugin's `io.kubernetes.cri.sandbox-id`, as runc's shim does, and answers the running process's socket for the Pod's other containers. The process connects to the node agent on its first create, from the configuration file the handler's `ConfigPath` option names (ADR 0126 item 3), and refuses a later create naming another handler.
3. **The shim raises the task events and keeps only what its own lifetime needs.** It publishes `/tasks/create`, `/tasks/start`, `/tasks/exec-added`, `/tasks/exec-started` and `/tasks/delete` after the node agent answers each call, and for each started process it waits on the node agent's `Wait` and publishes `/tasks/exit`, asking again while the node agent cannot be reached. It holds the ids of the containers it serves only to answer `Shutdown`, which exits the process once none is left; this is not a record of containers or processes in ADR 0126 item 1's sense, which the node agent alone keeps.
4. **A create writes the handler's configuration into the bundle**, as `mica-shim.json`, readable by root alone. `delete` reads it from the bundle containerd runs it in and asks that node agent to kill and delete the container; a bundle without it never reached a node agent, and `delete` answers it as killed. The Task API calls ADR 0126 item 7 leaves out, and a create that restores a checkpoint, are answered `Unimplemented`.
5. **The Talos system extension is an OCI image `make packages` builds** with `packaging/talos/build.sh`: `manifest.yaml` (name `mica-shim`, the release's version, Talos `>= v1.9.0`) and `rootfs/` holding `/usr/local/bin/containerd-shim-mica-v2`, `/usr/local/share/mica/shim/mica-light.json` and `mica-computer.json`, and `/etc/cri/conf.d/20-mica.part`, which adds the handlers `mica-light` and `mica-computer` of runtime type `io.containerd.mica.v2` with `runtime_path` set and each one's `ConfigPath`. It is written as an OCI image layout tar by `tooling/packages`'s `mica-ociimage`, in Go and without a container engine, every entry owned by root and dated `SOURCE_DATE_EPOCH`, so the same inputs give the same image. Publishing and signing it are the release's (garamsh/mica#1114); the operator adds it to a node's schematic ([ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md)).

## Consequences

- `shim/` is in the service layout: `cmd/containerd-shim-mica-v2/main.go`, `internal/forward` (ADR 0126's forwarding), `internal/task` (the Task API, its events and the ttrpc plugin) and `internal/manager` (`start`, `delete`, `-info`).
- The shim module requires containerd's modules and their dependencies, which `make lint-modules` keeps at the versions the workspace's other modules require.
- A containerd 2.3 or later starts the shim through its compatibility path; containerd marks that path for removal, so the move in item 1 has a deadline set by containerd, not by us.
- The handler configuration paths under `/usr/local/share/mica/shim/` are Talos's; the `mica-node` package (garamsh/mica#1113) places its own for other distributions.

## Signs the decision was wrong

- A containerd release in Talos's supported range stops starting the shim, or the 2.2 line stops receiving security fixes while Talos still ships a containerd older than 2.3.
- Pods do not stop in the API server after their VM's process ends, which says the exit events are lost between the node agent and containerd.
- Shim processes outlive their Pods, which says `Shutdown`'s count drifts from what containerd thinks the shim serves.

## Options considered

- **containerd 2.3 or 2.4's library and the bootstrap protocol.** The current line, but the shim then refuses to start under the containerd 2.0 to 2.2 of the Talos releases in use.
- **One shim process per container.** Simpler naming, but a process per container of every Pod for a shim that only forwards.
- **The node agent raises the task events** through containerd's event service. Puts containerd's address and namespaces in the node agent, and the shim library already hands the shim a publisher.
- **A container engine (`docker build`, `buildah`) for the extension image.** Adds an engine to `make packages`, and its output is not byte-for-byte the same between runs without further work.

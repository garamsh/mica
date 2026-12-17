# shim

`containerd-shim-mvmd-v2`, mvmd's containerd shim v2: containerd runs it for the runtime type `io.containerd.mvmd.v2` of the handlers `mvmd-light` and `mvmd-computer`, and it turns each containerd Task API call into a shim API request (`lib/shimapi`) to the node agent on the same node, doing no VM work itself ([ADR 0126](../docs/architecture/adr/0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md), [ADR 0153](../docs/architecture/adr/0153-the-shim-is-built-on-containerds-shim-library-of-the-2-2-line-so-it-starts-under-every-containerd-2-raises-the-task-events-itself-and-ships-to-talos-as-a-system-extension-image-make-packages-builds.md)).

- `cmd/containerd-shim-mvmd-v2/` registers the Task API with containerd's shim library and hands it control.
- `internal/manager/` is what containerd runs as a short command: `start` launches one shim process per Pod and answers its socket, `delete` cleans up after a shim process is gone from the configuration the create kept in the bundle, `-info` answers the runtime.
- `internal/task/` serves the Task API over ttrpc: it connects to the node agent from the handler's `ConfigPath` on the first create, forwards each call, and raises the task events containerd's CRI plugin follows, `/tasks/exit` from the node agent's `Wait`.
- `internal/forward/` reads a handler's configuration and the bundle, forwards each call, and translates the node agent's status codes.

Its tests run against `lib/shimapi/shimapifake` over a Unix socket. The Talos system extension that carries the binary is built by `packaging/talos/build.sh` from `make packages`.

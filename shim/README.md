# shim

The core of `containerd-shim-mvmd-v2`, mvmd's containerd shim v2: it turns each containerd Task API call into a shim API request (`lib/shimapi`) to the node agent on the same node and does no VM work itself ([ADR 0126](../docs/architecture/adr/0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md)).

- `config.go` reads the configuration file of one containerd runtime handler.
- `bundle.go` reads what a create forwards from the bundle: the OCI specification whole, whether the container is its Pod's sandbox, the sandbox it belongs to, and the Pod's cgroup.
- `lifecycle.go` and `exec.go` forward each call and translate the node agent's status codes into the sentinels of `shim.go`.

Its tests run against `lib/shimapi/shimapifake` over a Unix socket.

# shimapi

The MICA shim API contract and its Go client: what containerd's shim for micad asks the node agent on its node ([ADR 0126](../../docs/architecture/adr/0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md)).

- `proto/` holds the authored `.proto` source; the meaning of each call is in `docs/architecture/shim-api.md`.
- `v1alpha1/` holds the generated Go for that version and, beside it, the hand-written request validation. A breaking change is a new package beside it.
- `shimapi.go` dials the node agent's Unix socket and refuses a node agent that does not serve the version this module speaks.
- `shimapifake/` is an in-memory implementation, the reference the conformance suite runs against and the node agent a shim's tests talk to.
- `shimapitest/` is the conformance suite; `conformance.md` maps each requirement to its scenario.
- Run `make generate` from the repository root after editing the `.proto` file, and commit the output.

# runtimeapi

The MICA runtime API contract and its Go client, for modules that import it.

- `proto/` holds the authored `.proto` sources; the meaning of each operation is in `docs/architecture/runtime-api.md`.
- `v1alpha2/` holds the generated Go for that version and, beside it, the hand-written outcome and request-validation helpers and `ReadExecOutput`, which reads an exec's output from an offset to its end and opens the stream again after the last byte it passed on when the transport breaks or a held command's stream ends. It returns an error that carries an outcome kind, `OutputGone` among them, and never skips output no longer held. A breaking change is a new package beside it.
- `v1alpha2/release.go` holds `Release`, the release of the version the package encodes, which a node reports in runtime info.
- `v1alpha2/runtimeapitest/` is the conformance test: `Run` drives an implementation over a gRPC connection, which must not check requests on the client's side, so `Dial`'s connection does not serve it. [conformance.md](./conformance.md) maps each numbered requirement of the specification to the scenario that checks it.
- `v1alpha2/runtimeapifake/` is an in-memory implementation that passes it, for a client's tests: `New`, `Provide` an image, and `Dial` for a connection to it.
- `handover/` is the protocol of the second socket, which gives the open descriptor a ticket of the runtime API stands for: `Socket` names it and `Receive` fetches.
- `runtimeapi.go` dials the node's Unix socket; the service client comes from the version package.
- `tooling/protogen/` at the repository root pins the generator (`buf` and the Go plugins) apart from `go.mod`. Run `make generate` from the repository root after editing a `.proto` file, and commit the output.

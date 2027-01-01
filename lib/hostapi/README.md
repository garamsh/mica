# hostapi

The contract of `mica-host`'s administration socket, version `v1alpha1`: HTTP with JSON on a Unix socket ([ADR 0265](../../docs/architecture/adr/0265-one-host-is-served-by-mica-host-a-program-beside-micad-that-shares-the-node-agents-code-keeps-each-sandbox-in-a-file-and-gives-each-client-a-socket-of-its-own-adding-to-adr-0216-and-adr-0213-item-12.md) item 9).

- `hostapi.go` holds the calls and what each answers.
- `problem.go` holds the RFC 9457 problems. A Sandbox that is refused is answered with the path of every field the host does not serve.

Whoever opens the socket may do everything. An alpha may change in any release.

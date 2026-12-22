# ADR 0079: naru's programs and modules take this repository's names, the route API is a module of its own, and `make lint-imports` holds the direction runtime ← hostd ← orchd

> Status: retired by PR #1250: the route API and the direction of mica-hostd and orch were removed; lint-imports holds runtime, mica-node and the shim (garamsh/mica#1148); it was accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #865, the second pull request after [ADR 0077](./0077-naru-joins-this-repository-with-its-history-its-units-keep-their-paths-and-its-decisions-keep-their-numbers-under-docs-architecture-naru.md), whose consequences name this step.

## Context

- **The names.** ADR 0077 brought naru's units in under their own names: modules `github.com/garamsh/naru/...`, programs `naru-hostd`, `naru-signer`, `naru-orchd`, `naru-proxy` and `naructl`. #865 renames them to this repository's, and keeps the API names and versions (`machines/v1alpha1`, the runtime API `v1alpha2`) and the `garam.run` zone.
- **What a name is also used as.** Some of the old names are not only names. The signer's sealed bundle derives its key with the info `naru-signer bundle v1`, and a replica signs `naru-signer replicate v1 <host>`. The signer's host authority is named `naru-signer-host-ca`, a replica's certificate `naru-signer`, and the Host header the signer answers to `naru-signer`. hostd's CreateMachine, CreateDisk and CreateDiskFromStream carry the request IDs `naru-hostd` and `naru-hostd-import`, which the runtime keeps with what it created. naru's image releases publish `naructl-<version>-linux-amd64`, and the upgrade tests read that asset from earlier releases. The metrics are named `naru_*` and the headers `X-Naru-*`.
- **The direction.** The runtime does not know its clients ([ADR 0001](./0001-micad-is-a-containerd-like-microvm-runtime-that-does-not-know-gaon.md)). The programs call one another in one direction: `mica-orchd` drives hosts through the host API that `mica-hostd` serves, and `mica-hostd` drives the runtime through the runtime API. `mica-proxy` answers from the routing table hostd writes for it. `make lint-imports` checked only that no unit imports another; it said nothing about which API a program imports, so orch could import the runtime API, or the runtime the host API, and pass.
- **The proxy and the host API.** The routing table's types were in `lib/hostapi`, so `proxy/` imported the whole host API, its client included, to read one file.

## Decision

**naru's modules are `github.com/garamsh/mica/<folder>` and its programs `mica-hostd`, `mica-signer`, `mica-orchd`, `mica-proxy` and `mica`; every name that is also a key, a signature domain, a certificate name, a stored request ID, a release asset name or an API name stays as it is; the routing table is the module `lib/routeapi`; and `make lint-imports` fails an import of an API against the direction runtime ← `mica-hostd` ← `mica-orchd`, with `mica-proxy` on the route API alone.**

1. **Modules.** Every module of ADR 0077 item 2 takes the path `github.com/garamsh/mica/<its folder>`. `naructl/` moves to `mica/`, and its module to `github.com/garamsh/mica/mica`.
2. **Programs.** `host/cmd/mica-hostd`, `host/cmd/mica-signer`, `orch/cmd/mica-orchd`, `proxy/cmd/mica-proxy` and `mica/cmd/mica`. Their names change wherever they are a program's name: the binaries the `Makefile` builds, the services and binaries `lib/init` and `lib/layout` run, their run directories under `/run`, their messages, their help, the documents and the operator steps. `naru-init` keeps its name: #867 deletes it.
3. **What keeps the old name.** The bundle's key info, the replica's signature domain, the host authority's and the replica certificate's names, the signer's Host header, hostd's request IDs, the `naructl-<version>-linux-amd64` asset of naru's image releases, the `naru_*` metrics and the `X-Naru-*` headers. Changing any of them changes what a running signer can decrypt, verify or trust, what the runtime matches a retried request against, or what an earlier release holds, for no gain in what the code says. The image release and its asset go with the image in #867.
4. **The route API.** `Route`, `RouteProtocol`, `CallerTrust`, the table orch puts to a proxy host (`Table`, formerly `hostapi.RoutesRequest`) and the file hostd writes from it (`File`, formerly `hostapi.RoutesFile`) move to the module `lib/routeapi`, which imports no other API. Their JSON does not change. `lib/hostapi` keeps the call that carries the table (`PUT /v1/routes`, `RoutesAnswer`) and its timing rules (`MaxRouteSkew`, `RouteAllowance`, `RouteRelease`, `CodeStaleTable`, `CodeLateTable`).
5. **The direction, checked.** `tooling/importcheck` holds a table of the API modules (`lib/runtimeapi`, `lib/hostapi`, `lib/routeapi`, `lib/orchapi`, `lib/machineapi`) and, for each bounded unit or module, the APIs it may import:
   - `daemon/`: the runtime API.
   - `host/`: the runtime API, the host API it serves, the route API it writes, and `lib/orchapi` for the enrollment, renewal and report calls hostd makes to orch.
   - `orch/`: the host, route, orch and Machine APIs; never the runtime API.
   - `proxy/`: the route API.
   - `lib/runtimeapi`, `lib/routeapi`, `lib/machineapi`: no other API. `lib/hostapi`: the route API. `lib/orchapi`: the Machine API.

   A module imports its own packages whatever the table says. A unit the table does not name, `e2e/`, `mica/` and `tooling/` among them, may import any API: they test or operate every layer. `make lint-imports` fails each import against the table, as it fails an import between units.
6. **garam.** garam imports `lib/machineapi` (and, through its workspace package, the modules it needs) under the new paths. Its import paths change; its code does not.

## Options considered

- **Rename every occurrence, keys and identifiers included.** One name everywhere, but a running signer could no longer open its own sealed bundle or verify a replica, and the runtime would see hostd's retried requests as new ones.
- **Keep the old program names and change only the module paths.** Fewer changes, but `naru-*` programs would ship in packages named for micad (#863), and #865 asks for the rename.
- **Leave the routing table in `lib/hostapi` and let the check allow the proxy the host API.** No move, but the proxy would keep the host API's client within reach, and "the proxy uses only the route API" could not be checked by module.
- **Check the direction by package, not by module.** A finer rule, but each API is already one module, and a table by module matches `lint-imports`' existing unit of account and the `go.mod` requirements a reader sees.
- **Forbid hostd's import of `lib/orchapi`.** A stricter arrow, but hostd's enrollment, renewal and reports are calls to orch by design (naru ADRs 0041, 0058, 0103 and 0122), and moving their types into the host API would put orch's endpoints in a module orch does not serve.

## Consequences

- garam switches its import paths from `github.com/garamsh/naru/...` to `github.com/garamsh/mica/...` when it next updates the module; until then it builds against naru's archived module. The `lib/machineapi` tag that garam requires is cut from this repository.
- A program that needs an API the table does not allow it fails `make lint-imports` and is a design change: a new ADR amends the table.
- The run directories move from `/run/naru-*` to `/run/mica-*`; a host image built before this change and one built after are not mixed on one host. The image itself goes in #867.
- `docs/architecture/structure.md` states the direction, and `docs/architecture/naru/structure.md` points to it.

## Signs the decision was wrong

- A change to the table is needed for most new features of hostd or orch, so the table records habit rather than a boundary.
- An identifier this ADR kept under the old name turns out to be read only as a name, and the difference confuses an operator more than once.

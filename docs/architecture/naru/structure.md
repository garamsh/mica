# Structure

> PR #1250 removed orch, the signer, the proxy, `mica-hostd`, the host mesh and the Machine API with the old cluster (garamsh/mica#1148). What this document says of them describes the code before that PR, which its links to removed documents point at; garamsh/mica#867 removed the Node image and init.

The shape naru is partitioned into, what may reference what, and when a new unit is earned.

## The shape

Unit, module, Node and host are used as the [glossary](./glossary.md) defines them. naru is divided by responsibility into units, one top-level folder per unit. A unit is a folder of Go modules, usually one, with its binaries under `cmd/`. `lib/` is the one folder that is not a unit: its modules are libraries the units link. Each folder is named for what it runs or publishes, never for a technical role.

Nothing here states what goes inside a unit, or how the units are deployed. A unit's own files follow `docs/convention/stack-go.md` §1; deployment is a separate decision.

## Units

The repository holds these top-level folders (garamsh/discussions Discussion #3 decisions 3, 4 and 6, and [ADR 0039](./adr/0039-init-dissolves-into-lib-init-called-by-host-and-node-and-controlplane-into-lib-vip-and-node-and-a-check-fails-an-import-between-units.md)). `host/`, `mica/`, `tooling/` and `lib/` exist. `orch/` and `proxy/` were removed by PR #1250, and `node/` by garamsh/mica#867.

- **`host/`**, the host: `mica-hostd` and `mica-signer` (which, with `mica-orchd`, a Node runs from the `naru-orch` system extension, [ADR 0055](./adr/0055-orch-and-the-signer-are-delivered-as-a-system-extension-a-squashfs-image-init-mounts-read-only.md)).
  - `mica-hostd` is the host API that creates, shows and destroys microVMs on a host through micad's runtime API. A service the host's configuration starts when it has `spec.host` ([ADR 0028](./adr/0028-naru-hostd-serves-a-host-api-over-mutual-tls-from-its-own-authority-and-creates-microvms-through-micads-runtime-api.md)).
  - `mica-signer` is the one process that holds the authorities' keys (`host/cmd/mica-signer`, `host/internal/signer`; [signer.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/signer.md)).
- **`proxy/`**, the routing proxy: `mica-proxy`, which terminates TLS for Machines' stable names and aliases and forwards over the host mesh ([proxy.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/proxy.md), [ADR 0112](./adr/0112-a-machine-is-reached-by-a-stable-name-through-naru-proxy-which-terminates-tls-reads-the-routes-orch-pushes-to-its-host-and-forwards-over-the-mesh-amending-adr-0085-items-3-5-and-6.md)). It is a unit because it has its own lifecycle, runs on chosen hosts only, and publishes a surface that stays stable while its inside changes: the routes file it reads (`lib/hostapi.RoutesFile`, at `lib/wire.ProxyRoutesFile`), the revision file it writes and its health endpoint. It reaches hostd through those files and `lib/`, never by import.
- **The egress gateway is not a folder here**: it is `sluice`, a program of garamsh/sluice, and `host/`, `orch/`, `mica/` and `lib/machineapi` import its control API and sealed format, `github.com/garamsh/sluice/egressapi` and `github.com/garamsh/sluice/sealed`, at the tag MICA pins ([egress.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/egress.md), micad [ADR 0151](../adr/0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)).
- **`orch/`**, the orchestrator across hosts: `mica-orchd` ([orch.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/orch.md)). It reaches the hosts and the operator's tool through `lib/orchapi` and `lib/identity`.
- **`mica/`**, a binary: the operator's command ([micad structure.md](../structure.md) §Repository layout). Its packages are internal.
- **`tooling/`**, tools, each a module of one folder. They are one unit: a module of `tooling/` may import another's public packages.
- **`lib/`**, library modules, one per concern, which no unit's binary is:
  - `lib/hostapi`: the host API's request and response types and its Go client, which `host/` served and `orch/` and `mica/` called ([ADR 0043](./adr/0043-the-host-api-snapshots-and-resumes-a-microvm-gives-it-a-fence-of-its-own-and-its-types-and-client-are-the-module-lib-hostapi.md)); its package `hostapitest` is the conformance test a host API implementation runs ([ADR 0107](./adr/0107-an-exposed-ports-protocol-is-one-type-spelled-tcp-or-udp-in-lib-wire-that-orchs-api-the-host-api-and-hostd-share-amending-adr-0085-items-4-and-6.md)).
  - `lib/routeapi`: the route API, the routing table (`Table`) orch puts to a proxy host through the host API and the routes file (`File`) hostd writes from it for `proxy/`, which reads it. It imports no other API, and it is the one API `proxy/` imports (MICA ADR 0079).
  - `lib/machineapi`: the Machine API's types and Go client, `machines/v1alpha1`, which `orch/` is to serve (#381) and garam requires as an external module, with its conformance test `machineapitest` and its in-memory implementation `machineapifake`: a family of three packages, as ADR 0108 item 2 names them ([machines.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md) §The API).
  - `lib/atomicfile`: the one write that replaces a file whole: a temporary file, fsync, rename and fsync of the directory, linked by `host/` and `mica/`.
  - `lib/metrics`: a daemon's Prometheus registry and the listener that serves it, linked by every daemon that serves `/metrics` on its `--metrics-addr`.
  - `lib/connlimit`: the bound on the connections a proxy holds at once, in all and from one client address, linked by `host/` for its exposure proxy and by `proxy/`.
- **Non-Go build inputs**: the guest kernel's configuration and the builder. They live in `image/`, below. `image/` is not split by unit.

The rules for units:

- **A top-level folder is one responsibility**: a unit, or a supporting responsibility (`lib/`, `image/`, `docs/`).
- **Units never import each other.** A module of `host/`, `mica/` or `tooling/` imports no package of another top-level folder's modules, only `lib/` and external modules, and a module of `lib/` imports no unit. `make lint-imports` checks it, checks the direction runtime ← `mica-hostd` ← `mica-orchd` of the APIs the programs import (MICA ADR 0079, `docs/architecture/structure.md`), and also fails when a module under the root is missing from `go.work`'s `use` list ([ADR 0039](./adr/0039-init-dissolves-into-lib-init-called-by-host-and-node-and-controlplane-into-lib-vip-and-node-and-a-check-fails-an-import-between-units.md)).
- **One Go module per executable unit**, its binaries under `cmd/<binary>/main.go`; `tooling/` holds several, one per folder. A binary of one unit may be run by another as a program.
- **A `go.work` at the root names every Go module**, and the root holds no Go package.
- **The modules agree.** `make lint-modules` fails when two modules require one dependency at different versions (indirect requirements included), declare a `go` directive other than `go.work`'s, or are among `PUBLISHED_MODULES` (`lib/machineapi`, `lib/runtimeapi`, which other repositories require) and require a module of `go.work` at the placeholder `v0.0.0-00010101000000-000000000000`, whose `replace` line a requiring repository ignores, rather than at a pseudo-version of a commit that holds it, and `make build` builds each module with `GOWORK=off`, so a missing `replace` or a requirement only the workspace satisfies fails there.
- **CI runs the parts of `make ci` that a pull request's changed paths need, and all of them on a push to `dev` or `main`, once a day and on a dispatch on `dev`, and on a pull request labelled `full-ci`** (`.github/workflows/ci.yml`, whose `ci-ok` check is the one to require; `.github/workflows/daily.yml` makes the daily dispatch): `lint` (`go vet`, shellcheck over the shell scripts, govulncheck over every module), `lint-imports`, `lint-modules`, `format`, `test` and `build`. A job that boots a VM runs on a pull request only where its change is one only that job can check and a mistake would be one of security or data, as the `vm-` filters of `ci.yml` name it; otherwise it runs on `dev` after the merge. No golangci-lint is configured, and the repository holds no `//nolint` directive.
- **A library linked by more than one unit, or required by another project, is a module of its own under `lib/`.** `lib/` holds no binary. There is no `shared/`, `utils/` or `common/`, and a package that one unit alone imports belongs to that unit. A module that requires a `lib/` module carries a `replace` to its folder, so builds with `GOWORK=off` resolve it.
- **A `lib/` module's packages are public.** The module's own folder holds one package, as `docs/convention/stack-go.md` §1 lays out a module that ships no binary, except where the module is a family of packages that belong together (ADR 0039).
- **A unit's folder is created by its first pull request**, and not before.
- **Non-Go build inputs live in one top-level folder, `image/`**: `image/pkgs/` holds the guest kernel's build and `image/builder/` the builder, with `image/build.env` beside them ([image.md](./image.md)). It holds no Go module, so it stays outside the units above and outside `go.work`.

## Boundaries and dependency direction

- **A unit is the boundary.** One folder per unit, named for what it runs or publishes and never for a technical role.
- **A unit is reached only through what it declares public.** Everything else it holds is internal, and reaching past that surface is a defect even where the language permits it.
- **A unit reaches another only as a program, or through `lib/`.** It imports no package of another unit, public or internal, and `make lint-imports` fails the build where it does. This is the side taken on whether a boundary may depend on a sibling, which the domain structure leaves contested ([ADR 0001](./adr/0001-the-repository-is-a-go-workspace-of-executable-units-partitioned-by-responsibility.md)); ADR 0039 narrows it from "only what the unit publishes" to "nothing".
- **Shared code sits below every unit, never beside one.** What two units both need is extracted into `lib/`, or owned by one unit and reached through what it publishes; it never becomes a sibling folder no unit owns.
- **A cycle between units means the split is wrong**, and so does a file that belongs in two of them.
- **A new unit is earned** by a responsibility with its own lifecycle and vocabulary, which something outside it depends on, and whose published surface can stay stable while its inside changes.

## Where the composition site lives

- **The application has one composition site.** It is the one place that constructs concrete implementations, and it decides which implementation each declared abstraction receives.
- **Every other unit receives what it depends on and constructs none of it**, whatever the shape makes the unit: a domain, a layer, or an adapter.
- **The composition site stays thin.** It constructs and passes; it decides nothing else.

Each executable unit has its own site: its `cmd/<binary>/main.go`, or the package that file calls where a test outside `cmd/<binary>/` has to reach it (`docs/convention/stack-go.md` §Project envelope).

## Decisions this rests on

- [ADR 0001](./adr/0001-the-repository-is-a-go-workspace-of-executable-units-partitioned-by-responsibility.md): the repository is a Go workspace of executable units, each its own module, partitioned by responsibility.
- [ADR 0039](./adr/0039-init-dissolves-into-lib-init-called-by-host-and-node-and-controlplane-into-lib-vip-and-node-and-a-check-fails-an-import-between-units.md): the units are `host/`, `node/`, `orch/`, `mica/` and `tooling/` over `lib/`; `init/` is `lib/init`; a check fails an import between units.
- [ADR 0028](./adr/0028-naru-hostd-serves-a-host-api-over-mutual-tls-from-its-own-authority-and-creates-microvms-through-micads-runtime-api.md): `mica-hostd` is a service binary of `host/`.
- [ADR 0006](./adr/0006-the-host-kernel-is-built-from-the-pinned-longterm-6-18-tarball-and-the-image-inputs-live-in-image.md): the host kernel's source and pin, and `image/` as the folder of the non-Go build inputs.
- [ADR 0114](./adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md): `node/` holds no `naru-ccm`, `naru-volumes`, `naru-vip` or `naru-fence`, and there is no `lib/vip`: naru runs no cluster on its Nodes.

## Open questions

- **How a unit is divided inside.** `docs/convention/stack-go.md` §1 lays out a service module, and no decision here adds to it. Until one does, this binds nothing.


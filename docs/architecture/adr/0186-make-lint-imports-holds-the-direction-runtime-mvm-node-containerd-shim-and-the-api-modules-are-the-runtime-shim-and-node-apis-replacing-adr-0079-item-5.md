# ADR 0186: `make lint-imports` holds the direction runtime ← `mvm-node` ← the containerd shim, and the API modules are the runtime, shim and node APIs, replacing ADR 0079 item 5

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0079](./0079-narus-programs-and-modules-take-this-repositorys-names-the-route-api-is-a-module-of-its-own-and-lint-imports-holds-the-direction-runtime-hostd-orchd.md) item 5 has `tooling/importcheck` hold the direction runtime ← `mvm-hostd` ← `mvm-orchd`, with `mvm-proxy` on the route API alone, over the API modules `lib/runtimeapi`, `lib/hostapi`, `lib/routeapi`, `lib/orchapi` and `lib/machineapi`. [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) added the shim and `lib/shimapi`, and [ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-mvmd-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) the node agent `mvm-node` serving `lib/nodeapi`. garamsh/mvmd#1148 removes orch, the proxy, `mvm-hostd` and the host, route, orch and Machine APIs, so four of the table's API modules and three of its bounded units are gone.

## Decision

1. **The API modules** are `lib/runtimeapi`, `lib/shimapi` and `lib/nodeapi`.
2. **The bounded units and modules:**
   - `daemon/`: the runtime API.
   - `host/` (`mvm-node`): the runtime API it calls, and the shim and node APIs it serves.
   - `shim/`: the shim API.
   - `lib/runtimeapi`, `lib/shimapi`, `lib/nodeapi`: no other API.
3. **What stays from ADR 0079 item 5.** A module imports its own packages whatever the table says; a unit the table does not name, `controller/`, `e2e/`, `mvmctl/` and `tooling/` among them, may import any API; `make lint-imports` fails each import against the table, as it fails an import between units.

## What this replaces

- ADR 0079 item 5's table, which PR #1250 retires with the rest of ADR 0079.

## Consequences

- garam's imports of `lib/machineapi` have nothing to import from this repository; its published tags stay.
- `mvmctl plugin build` imports the runtime API ([ADR 0185](./0185-mvmctl-plugin-build-runs-its-builder-vm-on-a-nodes-runtime-api-fenced-by-a-deadline-of-its-own-superseding-adr-0152-item-2.md)), which the table allows a unit it does not name.

## Signs the decision was wrong

- A new program between the node agent and the shim, or above the node agent, needs an arrow the table cannot say by module.

## Options considered

- **Drop the table and keep only the rule between units.** The shim could then import the runtime API, and the thin shim of ADR 0126 would no longer be checked.
- **Bound `controller/` and `mvmctl/` too.** Each imports what it operates, and neither is called by another program, so an arrow out of them protects no layer.

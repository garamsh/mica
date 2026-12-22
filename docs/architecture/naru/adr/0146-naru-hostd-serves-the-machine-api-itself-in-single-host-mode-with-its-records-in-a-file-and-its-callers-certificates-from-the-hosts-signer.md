# ADR 0146: naru-hostd serves the Machine API itself in single-host mode, with its records in a file and its callers' certificates from the host's signer

> Status: retired by PR #1250: single-host mode was removed with mica-hostd (garamsh/mica#1148); it was accepted; superseded as the desktop's interface by micad [ADR 0118](../../adr/0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md)
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#483. It adds to [ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) item 2, whose `v1` waits on a second production implementation, and to [ADR 0134](./0134-the-machine-api-has-numbered-spec-releases-a-server-answers-with-its-capabilities-and-an-openapi-description-checked-against-the-go-types-amending-adr-0108-item-2.md) with spec release 3. It follows the host-service decision of [ADR 0142](./0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md): the mode runs on a package host, not an image.

## Context

- **`v1` needs a second production implementation** ([ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) item 2, `docs/convention/interfaces.md`). Orch is the first; `lib/machineapi/machineapifake` is in-memory and counts only while the version is alpha. The decision in sauce's delegated scope (garamsh/discussions Discussion #6, comment 19993881) is that the second is a single-server naru mode, with no orch and no etcd.
- **It has a user.** garam's desktop runs a bot's workspace in a microVM through this mode (garamsh/discussions Discussion #9 §1), over the Machine API as the versioned contract between the two repositories (Discussion #9 §5).
- **Orch's Machine API is three layers** in `orch/internal`: `machineserver` (the HTTP handler and the credentials routes), `machines` (the service, the reconciler, placement and moves) and `machines/etcd` (the store). Its calls to a host go through the host API (`orch/internal/hostclient`).
- **hostd already does a host's half.** It creates, starts, stops and deletes microVMs, snapshots their disks, runs execs and reads and writes guest files through micad ([host.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/host.md)), and writes the routes file `naru-proxy` reads (`lib/wire.ProxyRoutesFile`). It keeps no record of its own: micad's is the truth, and a request is idempotent against it (host.md §A POST is idempotent by name).
- **The conformance test asks for the full caller surface.** `lib/machineapi/machineapitest` drives two callers with certificates of the role `caller`, another role, an anonymous client, a registration token and a renewal, aliases in granted domains, snapshots, restores, the event log and its cursor.
- **It also asserts `move: [cold]` on every Machine** (`machineapitest/info.go`, `machines.go`), because machines.md says "`cold` always". One host cannot move a Machine.

## Decision

**A `naru-hostd` started in single-host mode serves `machines/v1alpha1` itself, for the Machines of its own host. It keeps the Machine records in a file of its state directory, takes its callers' certificates from the signer on the same host, and runs no orch and no etcd.**

1. **Where it lives.** In `naru-hostd` (the `host/` unit), behind a flag that turns the mode on with the zone, `--machine-zone`, and its own listener, `--machine-api-addr` (port 7600, `lib/wire`, as orch's). The Machine API is served on that listener alone [MA-3]. The implementation is its own package in `host/internal`, written against `lib/machineapi` and calling hostd's microVM, snapshot and guest code in process; it imports nothing of `orch/`, so the import direction `runtime ← hostd ← orchd` holds.
2. **A single-host hostd has no orch.** It is not enrolled, does not join, and refuses the `orch` role on its host API. The host API stays for the operator's `naructl host` reads and writes.
3. **The records.** A file under hostd's state directory holds the Machines (spec, desired state, `id`, `generation`), the snapshots, the aliases, each caller's alias domains and each caller's event log, bounded as orch's is (20000 events, 7 days) [MA-19]. It is written whole and atomically (`lib/atomicfile`) on every change, and read at start. A Machine's microVM is `m-<id>-0`: the epoch never moves on one host.
4. **A reconciler on the host.** One loop, run at an interval and at once after a write, makes micad hold what the records ask, as orch's reconciler does for its hosts: create and start, stop, delete the microVM and its volumes and then the record, and report the phase from micad. A Machine whose shape the host cannot meet (its region, labels, GPUs or free capacity) stays `pending` with the reason [MA-33].
5. **Callers are trusted as orch trusts them.** Mutual TLS 1.3 with a certificate of the role `caller` that the signer's authorities issued, checked against the signed revocation list by `lib/identity`'s verifier [MA-5]. `register` and `renew` are passed to the signer on the same host over its unix socket, as an orch member passes them over its signer client [MA-6, MA-7]. Any other role is 403 [MA-9]. The signer runs on the host beside hostd ([signer.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/signer.md)); root makes a caller's token as now.
6. **Alias domains are configuration.** A caller's granted domains are a list in hostd's configuration, read at start, in place of orch's operator API [MA-20].
7. **Services are reached through the host's proxy.** hostd writes the routes file for the `naru-proxy` on its own host from its records, as it writes what orch pushes. Without a proxy on the host a Machine still runs; its services are not reached from outside.
8. **What it does not offer is a capability.** Its Machines report `move` empty: a single-host Machine never moves. `snapshot` is `volumes`, as orch's. `GET .../info` answers the same version and spec release as orch's and these capabilities [MA-1].
9. **Spec release 3.** machines.md's `move` becomes "the kinds of move the implementation can make of the Machine; an implementation that does not move Machines reports none", in place of "`cold` always". No call changes and a caller cannot ask for a move, so no caller's behaviour depends on the value. `machineapitest` asserts `cold` where `info` offers it, and that each Machine's kinds are a subset of `info`'s, as it already does.
10. **Conformance in CI.** A test of `host/` starts hostd in single-host mode in process, over the in-memory micad its tests already use, and runs `machineapitest.Run` against it. The same scenarios against a real micad on KVM are listed in the pull request that builds the mode, for the run on a KVM host (`verify-on-pc`).
11. **machines.md names it** as the second production implementation once item 10 passes in CI.

## Options considered

- **orch with a file store in place of etcd.** It would reuse `machines` and `machineserver` whole, so it would be the same implementation over another store: it would not find what the specification leaves ambiguous, which is what a second implementation is for, and it keeps orch's leader, members and host client for one host.
- **A new daemon over the host API.** A small server that calls hostd on loopback, as orch does. It adds a unit, a listener and a credential between two processes on one host to do what hostd can do in process.
- **A unix socket with peer credentials instead of caller certificates.** Simpler for a desktop, but it is not the interface the specification defines [MA-3, MA-5]: the conformance test could not run, and garam would speak two forms of the API.
- **hostd in single-host mode (taken).** One more mode of a daemon every host already runs, the fewest processes for a desktop (micad, hostd, the signer, and the proxy if services are reached), and an implementation of the specification written apart from orch's.

## Consequences

- hostd gains state of its own in single-host mode only; a hostd under orch stays without it.
- The work is split into issues of PR size: the record file and the reconciler; the Machine API listener with machines, start, stop, delete, info and events; snapshots, restore, exec and files; aliases and the routes file; registration, renewal and the conformance run in CI; and the spec release 3 change with its `machineapitest` change, which the other Duet reviews as a change of the contract garam uses.
- A desktop's set-up is a signer init, a caller token and hostd's flags. How a package host turns the mode on (a unit option or a configuration file) is garamsh/mica#863's.

## Signs the decision was wrong

- The single-host package and orch's `machines` keep growing the same code, and every fix lands twice: the two should share a library after all.
- garam's desktop needs something only a second host gives (a move, a spread), and runs orch for one host.
- The signer on a desktop is more set-up than garam's users accept, and a local trust that is not a caller certificate is asked for.

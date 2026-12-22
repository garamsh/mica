# ADR 0151: The egress gateway is sluice, a program of another repository; mvmd pins one sluice release by the tag of its modules, and mvm-hostd depends on its package, superseding ADR 0124 items 4 to 6

> Status: accepted; items 3 to 5 (hostd's side of the gateway, `mvm-hostd`'s drop-in, hostd finding the gateway's user) and item 2's package dependency and `SLUICE_VERSION` retired by PR #1250 with `mvm-hostd` (garamsh/mvmd#1148); `mvm-node` keeps the pinned modules
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0124](0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) made the egress gateway the one part of mvmd a desktop takes, run on its own by garam (items 4 to 6), and kept it "an independent part inside mvmd": `egress/`, `lib/egressapi` and `lib/sealed` here, released with mvmd. garamsh/sluice#1 moved the three, with their history, to [garamsh/sluice](https://github.com/garamsh/sluice), whose [ADR 0001](https://github.com/garamsh/sluice/blob/v0.1.0-dev.2/docs/adr/0001-sluice-owns-the-gateway-its-control-api-and-the-sealed-format-a-caller-owns-who-may-use-what-and-the-three-modules-are-released-under-one-tag.md) has sluice own the gateway, its control API and the sealed format, a caller own who may use what, and the three modules released under one tag that also names the release. garamsh/mvmd#1145 asks mvmd to delete its copy and use sluice's modules and release, under the names and defaults sluice chose: the program and package `sluice`, the unit `sluice.service`, the user `sluice` whose ID the host picks, the control socket `/run/sluice/control.sock`, `SLUICE_ARGS` in `/etc/sluice/sluice.env` and the state directory `/var/lib/sluice`. sluice's package depends on nothing of mvmd's: no `mvm.slice`, no `mvm-host-check.service`, no fixed user ID.

## Decision

1. **The gateway is sluice's.** mvmd holds no gateway code: `egress/`, `lib/egressapi`, `lib/sealed`, the package `mvm-egress`, its unit, its system user and the release's `mvm-egress` tarballs are gone. What a host's gateway does is [sluice's egress.md](https://github.com/garamsh/sluice/blob/v0.1.0-dev.2/docs/egress.md); this repository documents what mvmd does with it.
2. **mvmd pins one sluice release by its modules' tag.** The modules mvmd imports, `github.com/garamsh/sluice/egressapi` and `github.com/garamsh/sluice/sealed`, are required at one tag, now `v0.1.0-dev.2`, and that tag is the sluice release a host runs (sluice ADR 0001, "The control API is bound to one release"). The Makefile reads it from `go.mod` as `SLUICE_VERSION`; `packaging/build.sh` writes it into `mvm-hostd`'s dependency, `sluice` at exactly that version in each format's spelling; `mvm-pkgcheck` checks the dependency against it; and the install bundles name the same release. Moving the pin is one change of `go.mod` that moves all of them. mvmd builds no sluice package: a host installs sluice's from sluice's release.
3. **What stays mvmd's.** hostd's side (`host/internal/egress`): the table it sets for its Machines, their secrets and CAs, the records it reads and gives orch, and its health. The firewall's rules (`host/internal/network`), `mvmctl setup single-host`'s gateway key and `/etc/sluice/sluice.env`, the Machine API's secrets and gateway keys, and orch's secrets are unchanged in what they do.
4. **mvmd's drop-in.** `mvm-hostd` ships `/usr/lib/systemd/system/sluice.service.d/mvmd.conf`, which puts the gateway in `mvm.slice` and behind `mvm-host-check.service` as [ADR 0080](0080-mvmd-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mvm-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) has every host service of mvmd's. A host that runs sluice without mvmd gets neither.
5. **hostd finds the gateway's user by name.** The rule that holds the gateway to no mail port ([ADR 0105](0105-a-host-holds-each-machines-egress-to-no-mail-port-a-rate-and-a-number-of-open-connections-in-its-table-inet-naru-and-keeps-what-a-create-asked-for-as-an-mvmd-annotation.md)) matches the ID the host gave the user `sluice`, which hostd looks up at its start when it both sets the firewall (`--management-prefix`) and routes Machines to a gateway (`--machine-gateway`), refusing to start when the host has no such user. `lib/wire.EgressUID`, 6004, is gone, and mvmd puts no `sysusers.d` entry for `sluice`: sluice's package creates the user before `mvm-hostd`'s is installed, so an entry of mvmd's could not fix its ID.
6. **The defaults are sluice's.** `lib/wire.EgressControlSocket` is `/run/sluice/control.sock` and `lib/wire.EgressUser` is `sluice`; ports 3128 and 8090 are unchanged. The path in a Machine where hostd writes its CA, `/etc/mvm-egress`, is hostd's choice and stays, so a running Machine's environment does not change.
7. **Superseded.** ADR 0124 items 4 to 6 (the gateway run on its own, a workspace by its Unix sockets, what a socket proves) are sluice's to decide, in its own ADRs, and its premise that the gateway is an independent part inside mvmd is withdrawn. Item 1's "on a desktop mvmd provides one thing: the egress gateway" now reads: on a desktop mvmd provides nothing; garam takes sluice.

## What this amends

- [ADR 0083](0083-the-egress-gateway-is-a-host-service-mvmd-starts-and-manages-puts-in-a-short-lived-token-where-the-provider-issues-one-and-substitutes-only-in-headers-unless-a-secret-opts-in-to-the-body-or-query-amending-adr-0081.md) item 1: the gateway is a unit of sluice's package that `mvm-hostd` starts, not a unit of this repository; its control interface is sluice's, pinned by tag (item 2), not internal to one mvmd release.
- [ADR 0080](0080-mvmd-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mvm-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md): the gateway is not one of the packages built from mvmd's version; `mvm-hostd` depends on `sluice` at the pinned sluice version.
- [ADR 0104](0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md): "only mvm-egress opens it" reads "only the gateway, sluice, opens it"; the sealed format is `github.com/garamsh/sluice/sealed`.
- [ADR 0105](0105-a-host-holds-each-machines-egress-to-no-mail-port-a-rate-and-a-number-of-open-connections-in-its-table-inet-naru-and-keeps-what-a-create-asked-for-as-an-mvmd-annotation.md): the gateway's user is `sluice` with the ID the host gave it (item 5).

## Consequences

- A change to the gateway is a pull request to sluice and a release there, then a change of the pin here; a fix to the gateway alone needs no mvmd release once the pin moves, and an mvmd release can ship with a gateway it did not build.
- `make packages` and `make test-fleet` need sluice's package: `make packages` only to check `mvm-hostd`'s dependency, `make test-fleet` to install it (`SLUICE_PACKAGES_DIR`). Until sluice publishes packages (garamsh/garam#3015), the fleet runs on packages built from sluice at the pinned tag.
- The release has seven assets fewer, the four `mvm-egress` tarballs and the gateway's three package files.
- `tooling/importcheck` no longer bounds what the gateway imports; sluice's own checks do.
- sluice v0.1.0-dev.2's optional secret `pathPrefix` ([sluice ADR 0002](https://github.com/garamsh/sluice/blob/v0.1.0-dev.2/docs/adr/0002-a-secret-is-put-in-only-for-its-hosts-and-the-paths-under-its-path-prefix-which-the-seal-binds-only-when-the-secret-names-one.md)) is not in the Machine API yet (garamsh/mvmd#1156); a seal without it is the same as dev.1's, so pinning dev.2 changes nothing a caller sees.

## Signs the decision was wrong

The pin falls behind sluice because moving it costs a release here each time, or a gateway fix waits on an mvmd release. hostd and sluice disagree about the control API at one tag, which the tag was to prevent. A host needs the gateway's user at a fixed ID after all, for a rule written before hostd runs.

## Options considered

- **Keep a copy in mvmd and sync it.** Rejected: two copies of the code that holds secrets drift, and sluice ADR 0001 makes sluice the owner.
- **Ship `/etc/sysusers.d/sluice.conf` with ID 6004, as the issue allows.** Not taken: sluice's package is installed first, as `mvm-hostd`'s dependency, and creates the user with an ID the host picks, so mvmd's entry would fix the ID only on a host where it was installed earlier by hand; looking the ID up works on every host.
- **Pin v0.1.0-dev.1.** Rejected: garamsh/mvmd#1145 names v0.1.0-dev.2, and its one addition, `pathPrefix`, is optional and changes no seal that leaves it empty.

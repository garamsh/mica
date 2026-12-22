# ADR 0101: The packages' state directories are one per program, named for it, and the image keeps /var/lib/naru until #867 removes it

> Status: retired by PR #1250: the state directories of mica-hostd, mica-signer and mica-orchd and the move from /var/lib/naru were removed with those packages (garamsh/mica#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #993 item 1. sauce instructed on 2026-12-12 that names left over from merging naru are replaced before the first release; the lead chose the paths below and, for the image, the boundary in item 4. [ADR 0102](./0102-the-internal-names-of-naru-are-renamed-to-mica-before-the-first-release-the-configuration-apiversion-the-disk-stream-media-type-the-packaged-guest-kernel-and-the-build-and-test-variables.md) renames the other internal names.

## Context

- **Two shapes use one tree.** A package host runs `mica-signer`, `mica-orchd` and `mica-hostd` as systemd units; their state is under `/var/lib/naru/{signer,orch,hostd}` through `StateDirectory=naru/<name>`. An image Node's init mounts the data disk at `/var/lib/naru` (`lib/wire.DataMount`) and starts the same binaries, which rely on those paths as flag defaults.
- **The image goes away.** `lib/init` and `image/` are removed with #867.

## Decision

1. **Each program has its own state directory, named for the program, and the unit's `StateDirectory` is that name:** `/var/lib/mica-signer`, `/var/lib/mica-orchd`, `/var/lib/mica-hostd`. The sysusers homes of `mica-signer` (6001) and `mica-orchd` (6002) are the same paths; the UIDs do not change.
2. **micad's runtime directory is `/run/mica` and its static files are under `/usr/lib/mica/`.** The package already installs the guest kernel and initrds under `/usr/lib/mica/guest`; no package path under `/run/naru` or `/usr/lib/naru` remains.
3. **The flag defaults of `mica-signer`, `mica-orchd` and `mica-hostd` are the new directories**, and `mica gen cluster-host` and `mica setup single-host` write them. `mica`'s own state is `/var/lib/mica/single-host` and `/var/lib/mica/callers`.
4. **The image keeps `/var/lib/naru` until #867 removes it.** `lib/layout`, `lib/init`, `lib/wire`, `image/` and their tests are not renamed. Because an image Node's daemons used the old defaults, init now passes each such path explicitly: for orch `--renewed-cert` and `--ca-store`, for hostd `--client-ca-store`, `--leader-token-file`, `--revocation-file`, `--tunnel-key` and `--networks-state`. The signer already received `--dir` and `--node-dir`. An image Node therefore keeps its state on the data disk. `/run/naru/registry` and `/usr/lib/naru/extensions` are image paths and stay.

## Consequences

- **A package host installed before this change upgrades in place.** The packages of `0.1.0~dev.6` hold state under `/var/lib/naru/{signer,orch,hostd}`, as do `mica`'s `single-host` and `callers`. Each package's post-install script, on an upgrade and before it restarts a unit, renames each old directory to the new name when the old exists and the new does not (a rename on one file system, so owner, mode and contents are kept), with the package's running units stopped for it and started again, and moves the home of the system user with it. The signer's package also moves `/var/lib/naru/signer-setup` (the directory new-cluster.md has the operator make) to `/var/lib/mica-signer-setup`. In the same window it rewrites the old directory prefix to the new in every `/etc/mica/*.env`, because the daemons' flags name these directories, hostd's the signer's node pair across packages, keeps each original as `<file>.pre-0101`, and restarts the unit of another package whose env file it changed, so the order of the packages' upgrades does not matter; before it stops anything it fails when an env file names a `/var/lib/naru` path that no package moves. A fresh install touches nothing. A directory that cannot be renamed stays where it is, the units stay stopped and the install fails naming it, because a unit started without its state makes a new signer key, a new etcd cluster or a new tunnel key; the script deletes no state. Where both directories exist it moves nothing and says so. `docs/operations/upgrade.md` §From a package that kept its state under /var/lib/naru gives the operator's side, and `packaging/postinstall-test.sh` tests the script in a temporary root. Three aurora nodes carry the old paths.
- `lib/init` carries a few explicit arguments that #867 deletes with it.
- The defaults documented in `docs/architecture/naru/host.md` and `signer.md` are the package's, with the image's override stated.

## Signs the decision was wrong

- #867 slips far enough that the image's explicit paths and the package's defaults diverge again in a change nobody checks against both. If so, one place should hold the directory names, not two.

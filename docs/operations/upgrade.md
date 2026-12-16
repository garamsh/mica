# Upgrading mvmd with Machines running

The steps that replace mvmd's binaries or configuration on a host whose Machines keep running: what a restart of mvmd keeps and loses, the order, and how to go back.

Checked as `README.md` states. Every step here rests on reading the code and the architecture documents it cites, except where it says it was run.

## Contents
- What a restart keeps and what it loses
- Before you stop mvmd
- The order
- Upgrading the packages
- What this does not cover
- Going back

## What a restart keeps and what it loses

mvmd's Machines run as processes of their own: each VMM runs under its own `mvmd-supervisor`, which is outside mvmd's cgroup when the unit is as [install.md](./install.md) §Install the unit has it. So stopping mvmd stops neither (`docs/architecture/runtime.md` §Fencing).

| Kept | Lost |
|---|---|
| Every Running and Paused Machine, until the recorded fencing expiry | The clients' calls while mvmd is down. A `SIGTERM` waits for the calls in flight (the server's graceful stop, `daemon/internal/app/app.go:315`, read), so a long call delays it; a kill leaves the state each operation's "After failure" column names (`docs/architecture/runtime-api.md` §Operations) |
| The records, the disks, the snapshots, the images, the boot sets a client added (`state_dir`) | The clients' open streams, console sessions and exec output reads; a client opens them again |
| The fencing deadline, which keeps counting while mvmd is down | The event log, which is in memory and holds the last 1024 events (`daemon/internal/app/app.go:42`); a client that watches events starts from what Inspect and List say |
| The taps, and the nftables table `mvmd`, which mvmd replaces from its records before it serves a call | The results of probes, which the daemon reads again from each guest it follows (`docs/architecture/adr/0057-a-machine-keeps-its-probes-and-the-daemon-follows-the-agents-results-in-memory-and-streams-each-change.md`) |

The supervisor outlives the upgrade. A Machine's supervisor is the binary that started it, and it stays until the Machine is next started. A new mvmd speaks to the supervisors of its own release and of earlier releases that reported no API version, and refuses to start, before it changes anything, beside a supervisor that reports another: the error names the Machine and the version, and the operator stops that Machine with the mvmd that started it, or waits for its fencing expiry (`docs/architecture/adr/0070-mvmd-speaks-the-supervisor-api-of-its-own-release-and-refuses-to-start-beside-a-supervisor-that-speaks-another.md`).

## Before you stop mvmd

1. **Read the deadline.** The fencing deadline keeps counting while mvmd is down, and the client cannot renew it then. If the expiry passes in the gap, every supervisor ends its VMM (`docs/architecture/runtime-api.md` §Fencing deadline). Ask the node to Inspect the deadline, and find the time left and the last renewal number.
2. **Renew it for the gap.** Renew the deadline with a length that covers the whole stop, the start and the time mvmd takes to restore, with the margin the client keeps for its own validity, and a renewal number above the last. A Machine created `fenced` has a fence of its own, which is renewed the same way by naming the Machine, and it needs the same length (`docs/architecture/runtime-api.md` §Fencing deadline).
3. **Stop the client's calls that change state**, so that none is accepted and then cut off by the stop. On a naru host the client is `mvm-hostd`: pause it for the window, and let it renew again once mvmd answers.
4. **Place the new files beside the old.** Put the new `mvmd` and `mvmd-supervisor` at new paths, and the pinned files the new configuration names at new paths, with their digests. Do not overwrite a binary a process is running: write to a new name and rename, since a running file cannot be opened for writing and a running process keeps the file it started from.
5. **Keep every name a Machine records.** A Machine records the name of its kernel and, in the OS form, of its boot set. A name the new configuration no longer offers strands the Machines that recorded it: they fail to start with the name in the error, and their records and disks are kept (`docs/architecture/adr/0045-a-node-offers-named-kernels-a-machine-records-the-name-it-is-created-with-and-a-restore-matches-the-recorded-digest.md` §Consequences). A name may point at a new file, which a Machine boots at its next start.
6. **Check the new configuration while the old mvmd runs.** Run `/opt/mvmd/mvmd -check -config <new file>` with the new binary. It loads the configuration, checks the digest of each pinned file, the kernel's Landlock ABI and `mkfs.ext4`, prints what it covered on standard error, and exits 0, or 1 with the reason. It opens no database and no socket, makes no directory and starts nothing, so it can run beside the old mvmd. It does not check the host's forwarding sysctls, the network, the cgroups or the state directory's file system, which only a start does. Keep the old configuration to go back with.

## The order

1. Stop mvmd with `SIGTERM`, as `systemctl stop mvmd` does. It stops serving, ends its streams and exits with code 0, and removes the socket (run on the `memory` Driver). The supervisors and their VMMs go on.
2. Move the `supervision.binary` and the other paths to the new files in the configuration, if they changed.
3. Start mvmd: `systemctl start mvmd`. Wait for the socket, which exists only after the restore (`daemon/internal/app/app.go:267`, read). mvmd then, in this order, ends the converter VMs a previous mvmd left, sweeps the image cache, reattaches to each supervisor, settles each Machine against the live supervisors, and compares the deadline with the clock: if the expiry has passed it stops every Machine first, and if not the remaining time is what is left of the recorded expiry, never the full length (`docs/architecture/runtime.md` §State and stability; `docs/architecture/runtime-api.md` §Fencing deadline).
4. Ask the node to list its Machines and Inspect the deadline. A Machine that was Running has its state, unless its supervisor is gone: then it is Stopped with the reason "the VMM ended while mvmd was not running" ([recovery.md](./recovery.md) §After mvmd crashes).
5. Have the client renew the deadline as it did, and let it resume its calls.

Only one process holds `mvmd.db`, so the new mvmd cannot start while the old one runs: it fails after a second with `open .../mvmd.db: timeout` (run on the `memory` Driver). Stop the old one first.

A Machine that is stopped and started again now runs under the new supervisor binary, and a Machine that is not stays on the old one. To move every Machine, the client stops and starts each, which is its decision.

## Upgrading the packages

On a host installed from the packages ([install.md](./install.md) §Install the packages), the package manager replaces the files and restarts the units (read; not yet run on a host).

1. Do steps 1 to 3 of Before you stop mvmd: the deadline covers the restart, and `mvm-hostd`, which renews it, restarts in the same upgrade.
2. Upgrade every package of the release together: fetch and check the new release's files as step 1 of Install the packages in [install.md](./install.md) says, comparing the key's fingerprint with garam.sh's again (a host installed from the repositories at `https://dl.garam.sh/mvmd/apt/`, [install.md](./install.md) step 1, runs `apt update && apt upgrade` or `dnf upgrade` instead, after the same comparison; a pre-release is in neither, [ADR 0116](../architecture/adr/0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md)), then `apt install ./<package>_<version>_amd64.deb ...` with every `.deb` of it that the host has installed, or `dnf upgrade ./*.rpm`, or on Arch `pacman -U` with every `.pkg.tar.zst` file, each with its `.sig` beside it. The packages depend on each other at one exact version, so the package manager moves them as a set, which also keeps orch and hostd of different releases only for the length of the upgrade (naru ADR 0145).
3. Each package's post-install script, which pacman runs as `post_upgrade` ([ADR 0086](../architecture/adr/0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md)), reloads systemd and runs `systemctl try-restart` on its own unit: a unit that ran restarts on the new binary, and one that was stopped stays stopped. `mvmd.service` renders its configuration again from `/etc/mvmd/mvmd.json.tmpl`, the new `guest.json` and the new `vmm.json` of each VMM package, so a release that changes the guest kernel, the initrds or a VMM binary needs no change to the template. A VMM package's post-install script restarts `mvmd.service` the same way and stops nothing ([ADR 0090](../architecture/adr/0090-each-vmm-ships-as-an-mvm-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-mvmds-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md)): the package manager replaces the binary at its path by rename, a running VMM keeps the file its supervisor started it from, and each Machine runs the new VMM from its next start (read; dpkg's rename was run here with a stand-in binary, rpm's and pacman's were not). A Machine's supervisor stays the one that started it, as above; the new `mvmd-supervisor` replaces the file at its path by rename, which a running supervisor does not notice. The egress gateway, `sluice`, is not one of mvmd's packages: it is upgraded from the sluice release a new mvmd release pins, and its package restarts `sluice.service` on an upgrade ([ADR 0151](../architecture/adr/0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mvmd-pins-one-sluice-release-by-the-tag-of-its-modules-and-mvm-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)): the restart ends the tunnels the gateway carries, and it starts with no table, so it listens nowhere until its table is set again over its control socket ([naru/egress.md](../architecture/naru/egress.md)).
4. Do steps 4 and 5 of The order.

The supervisors and VMMs are in `/sys/fs/cgroup/mvmd-supervisors` and `/sys/fs/cgroup/mvmd-vmm`, outside every unit, so neither the restart nor a removal of the packages stops a Machine. A removal stops and disables the package's units and leaves the Machines running until their fencing expiry.

### From a package that kept its state under /var/lib/naru

The packages of `0.1.0~dev.6` kept the state of the signer, orch and hostd under `/var/lib/naru/signer`, `/var/lib/naru/orch` and `/var/lib/naru/hostd`; the packages after it keep it under `/var/lib/mvm-signer`, `/var/lib/mvm-orchd` and `/var/lib/mvm-hostd`, and `mvmctl`'s own state under `/var/lib/mvmctl/single-host` and `/var/lib/mvmctl/callers` ([ADR 0101](../architecture/adr/0101-the-packages-state-directories-are-one-per-program-named-for-it-and-the-image-keeps-var-lib-naru-until-867-removes-it.md)). The upgrade moves the state itself; the operator does nothing beyond step 2 above. Each package's post-install script, on an upgrade and before it restarts a unit:

- finds each old directory of its package and, when the old one exists and the new one does not, stops the package's units that run, renames the directory (the same file system, so its owner, mode and contents are kept and nothing is copied), changes the home of the system user from the old directory to the new one, and starts again the units it stopped. A unit that was stopped stays stopped. The signer package moves `/var/lib/naru/signer-setup`, which [new-cluster.md](./new-cluster.md) has the operator make for the root certificate and the revocation public key, to `/var/lib/mvm-signer-setup` with it.
- in the same window, replaces each moved old directory by the new one, as a path prefix (`/var/lib/naru/signer` is rewritten, `/var/lib/naru/signer-setup` is a name of its own and has its own rewrite), in every `/etc/mvmd/*.env`, because the flags name them and hostd's name the signer's node pair. The original of each file changed is kept as `<file>.pre-0101`, a line names each file, and the unit of each other package's env file that changed is restarted. The packages may be upgraded in any order: whichever of the signer and hostd goes first, the signer's script rewrites hostd's flags and restarts hostd, and hostd's own script moves its own directory (the order the package manager takes is not something the packages fix; `packaging/postinstall-test.sh` upgrades the signer, orch and hostd packages in four orders).
- before it stops anything, fails the upgrade when an env file names a `/var/lib/naru` path that no package moves, with the file and the path in the message; nothing is stopped, moved or rewritten then.
- leaves a fresh install alone, and an upgrade whose old directory is absent or a symbolic link.
- when both the old and the new directory exist, moves nothing and prints a line naming both; the unit then uses the new one. If the state is in the old one, stop the units and run `mv -T <old> <new>` after removing the new directory, which holds only what the unit made since.
- when it cannot move a directory (another file system, or the rename fails), leaves the old directory where it is, leaves the package's units stopped, and fails the upgrade with a line naming the directory. A unit started without its state would make a new signer key, a new etcd cluster or a new tunnel key. The operator moves the directory by hand with `mv -T <old> <new>`, starts the units, and runs the package manager's install again.

`/var/lib/naru` itself is removed when the moves leave it empty. (The move is run by `packaging/postinstall-test.sh` in a temporary root with stand-ins for `systemctl`; it has not been run against a host.)

## What this does not cover

- A change to the shape of `mvmd.db` between two releases: the repository holds no migration, and whether an older mvmd reads what a newer wrote has not been tried. A record a mvmd cannot read is not discarded: the Machine is Faulted with the reason, and its stored bytes stay (`daemon/internal/machine/restore.go:22`, read).
- A change of the host's kernel or of the VMM binary under running Machines. A new VMM binary applies to the next start of each Machine, and until then the new mvmd drives a VMM of the previous version, which the Driver checks only at Boot. A new host kernel needs a reboot, which is [recovery.md](./recovery.md) §After the host reboots.

## Going back

Put the old binaries and configuration back and start mvmd as above, within the same deadline. On a package host, install the previous release's packages, all of them: `apt install --allow-downgrades ./<package>_<version>_amd64.deb ...` from that release's files at `https://dl.garam.sh/mvmd/<version>/`, which the store never deletes; on dnf, `dnf downgrade` to the version, or `dnf install ./*.rpm` with the files; on Arch, `pacman -U` with the previous release's `.pkg.tar.zst` files. The units restart as on an upgrade. Nothing here was tried: the old mvmd has to read the records the new one wrote, and no step of this document has been run against a pair of releases.

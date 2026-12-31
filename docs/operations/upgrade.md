# Upgrading MICA with Machines running

The steps that replace MICA's binaries or configuration on a host whose Machines keep running: what a restart of micad keeps and loses, the order, and how to go back.

Checked as `README.md` states. Every step here rests on reading the code and the architecture documents it cites, except where it says it was run. "Run in CI" is `make test-host-upgrade` (`e2e/host/upgrade_test.go`), a part of every full CI run: it installs the release before from its `.deb` files on an Ubuntu host with systemd, upgrades the packages to the tree's under running, paused and stopped Machines and a snapshot, goes back, upgrades again and removes the packages, on Firecracker and then on Cloud Hypervisor. It was first run from v0.4.2. Not run there: an rpm or Arch host, a host without the packages, a client-added boot set, a Machine `fenced` or in the OS form, and a deadline that passes in the gap.

A host that runs v0.1.x, whose packages are `mvmd` and `mvmctl`, is not upgraded but moved: [move-from-v0-1.md](./move-from-v0-1.md).

## Contents
- What a restart keeps and what it loses
- Before you stop micad
- The order
- Upgrading the packages
- What this does not cover
- Going back

## What a restart keeps and what it loses

micad's Machines run as processes of their own: each VMM runs under its own `micad-supervisor`, which is outside micad's cgroup when the unit is as [install.md](./install.md) §Install the unit has it. So stopping micad stops neither (`docs/architecture/runtime.md` §Fencing).

| Kept | Lost |
|---|---|
| Every Running and Paused Machine, until the recorded fencing expiry (run in CI: the same VMM and supervisor processes, the guest's memory and its files) | The clients' calls while micad is down. A `SIGTERM` waits for the calls in flight (the server's graceful stop, `daemon/internal/app/app.go:433`, read), so a long call delays it; a kill leaves the state each operation's "After failure" column names (`docs/architecture/runtime-api.md` §Operations) |
| The records, the disks, the snapshots, the images, the boot sets a client added (`state_dir`; run in CI but for the boot sets) | The clients' open streams, console sessions and exec output reads; a client opens them again |
| The fencing deadline, which keeps counting while micad is down, and its last renewal number (run in CI) | The event log, which is in memory and holds the last 1024 events (`daemon/internal/app/app.go:57`); a client that watches events starts from what Inspect and List say |
| The taps, and the nftables table `mcad`, which micad replaces from its records before it serves a call (run in CI: the host reaches a guest on the port its policy allows and on no other) | The results of probes, which the daemon reads again from each guest it follows (`docs/architecture/adr/0057-a-machine-keeps-its-probes-and-the-daemon-follows-the-agents-results-in-memory-and-streams-each-change.md`) |

The supervisor outlives the upgrade. A Machine's supervisor is the binary that started it, and it stays until the Machine is next started. A new micad speaks to the supervisors of its own release and of earlier releases that reported no API version, and refuses to start, before it changes anything, beside a supervisor that reports another: the error names the Machine and the version, and the operator stops that Machine with the micad that started it, or waits for its fencing expiry (`docs/architecture/adr/0070-micad-speaks-the-supervisor-api-of-its-own-release-and-refuses-to-start-beside-a-supervisor-that-speaks-another.md`).

**From v0.3.3 or earlier, on a node with userfaultfd:** a Firecracker Machine that release restored from a snapshot carries no record that it reads its memory from the snapshot as it is first touched, so the room a snapshot of it takes is not counted, and the kernel can kill its VMM while it writes one ([#1420](https://github.com/garamsh/mica/issues/1420)). After the upgrade, stop and start such a Machine, after saving its work, **before** you take a snapshot of it. On Kubernetes, [cluster-upgrade.md](./cluster-upgrade.md) §Upgrade the chart says what to do with Pods.

## Before you stop micad

1. **Read the deadline.** The fencing deadline keeps counting while micad is down, and the client cannot renew it then. If the expiry passes in the gap, every supervisor ends its VMM (`docs/architecture/runtime-api.md` §Fencing deadline). Ask the node to Inspect the deadline, and find the time left and the last renewal number.
2. **Renew it for the gap.** Renew the deadline with a length that covers the whole stop, the start and the time micad takes to restore, with the margin the client keeps for its own validity, and a renewal number above the last. A Machine created `fenced` has a fence of its own, which is renewed the same way by naming the Machine, and it needs the same length (`docs/architecture/runtime-api.md` §Fencing deadline).
3. **Stop the client's calls that change state**, so that none is accepted and then cut off by the stop. On a Kubernetes node the client is the node agent `mica-node`: pause it for the window, and let it renew again once micad answers.
4. **Place the new files beside the old.** Put the new `micad` and `micad-supervisor` at new paths, and the pinned files the new configuration names at new paths, with their digests. Do not overwrite a binary a process is running: write to a new name and rename, since a running file cannot be opened for writing and a running process keeps the file it started from.
5. **Keep every name a Machine records.** A Machine records the name of its kernel and, in the OS form, of its boot set. A name the new configuration no longer offers strands the Machines that recorded it: they fail to start with the name in the error, and their records and disks are kept (`docs/architecture/adr/0045-a-node-offers-named-kernels-a-machine-records-the-name-it-is-created-with-and-a-restore-matches-the-recorded-digest.md` §Consequences). A name may point at a new file, which a Machine boots at its next start.
6. **Check the new configuration while the old micad runs.** Run `/opt/mica/micad -check -config <new file>` with the new binary. It loads the configuration, checks the digest of each pinned file, the kernel's Landlock ABI and `mkfs.ext4`, prints what it covered on standard error, and exits 0, or 1 with the reason. It opens no database and no socket, makes no directory and starts nothing, so it can run beside the old micad. It does not check the host's forwarding sysctls, the network, the cgroups or the state directory's file system, which only a start does. Keep the old configuration to go back with.

## The order

1. Stop micad with `SIGTERM`, as `systemctl stop micad` does. It stops serving, ends its streams and exits with code 0, and removes the socket (run on the `memory` Driver). The supervisors and their VMMs go on.
2. Move the `supervision.binary` and the other paths to the new files in the configuration, if they changed.
3. Start micad: `systemctl start micad`. Wait for the socket, which exists only after the restore (`daemon/internal/app/app.go:388`, read). micad then, in this order, reattaches to each supervisor, settles each Machine against the live supervisors, compares the deadline with the clock, where a passed expiry stops every Machine and otherwise the remaining time is what is left of the recorded expiry, never the full length, and then ends the converter VMs a previous micad left and sweeps the image cache (`docs/architecture/runtime.md` §State and stability; `docs/architecture/runtime-api.md` §Fencing deadline).
4. Ask the node to list its Machines and Inspect the deadline. A Machine that was Running has its state, unless its supervisor is gone: then it is Stopped with the reason "the VMM ended while micad was not running" ([recovery.md](./recovery.md) §After micad crashes).
5. Have the client renew the deadline as it did, and let it resume its calls.

Only one process holds `micad.db`, so the new micad cannot start while the old one runs: it fails after a second with `open .../micad.db: timeout` (run on the `memory` Driver). Stop the old one first.

A Machine that is stopped and started again now runs under the new supervisor binary, and a Machine that is not stays on the old one, with its page server where the old one put it: one restored by v0.3.3 or earlier under a CPU limit can hang until its next start or restore ([kubernetes-node.md](./kubernetes-node.md) §Kernels whose CPU limits a page fault escapes). To move every Machine, the client stops and starts each, which is its decision.

## Upgrading the packages

On a host installed from the packages ([install.md](./install.md) §Install the packages), the package manager replaces the files and restarts the units (run in CI with apt).

1. Do steps 1 to 3 of Before you stop micad: the deadline covers the restart, and the client that renews it resumes once micad answers.
2. Upgrade every package of the release together: fetch and check the new release's files as step 1 of Install the packages in [install.md](./install.md) says, comparing the key's fingerprint with garam.sh's again (a host installed from the repositories at `https://dl.garam.sh/mica/apt/`, [install.md](./install.md) step 1, runs `apt update && apt upgrade` or `dnf upgrade` instead, after the same comparison; a pre-release is in neither, [ADR 0116](../architecture/adr/0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md)), then `apt install ./<package>_<version>_amd64.deb ...` with every `.deb` of it that the host has installed, or `dnf upgrade ./*.rpm`, or on Arch `pacman -U` with every `.pkg.tar.zst` file, each with its `.sig` beside it. The packages depend on each other at one exact version, so the package manager moves them as a set.
3. Each package's post-install script, which pacman runs as `post_upgrade` ([ADR 0086](../architecture/adr/0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md)), reloads systemd and runs `systemctl try-restart` on its own unit: a unit that ran restarts on the new binary, and one that was stopped stays stopped. `micad.service` renders its configuration again from `/etc/mica/micad.json.tmpl`, the new `guest.json` and the new `vmm.json` of each VMM package, so a release that changes the guest kernel, the initrds or a VMM binary needs no change to the template. A VMM package's post-install script restarts `micad.service` the same way and stops nothing ([ADR 0090](../architecture/adr/0090-each-vmm-ships-as-a-mica-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-micads-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md)): the package manager replaces the binary at its path by rename, a running VMM keeps the file its supervisor started it from, and each Machine runs the new VMM from its next start (run in CI with apt; rpm's and pacman's renames were not). A snapshot is restored in the VMM version that saved it, where the new release carries it (run in CI: Cloud Hypervisor v54.0's by the release after v0.4.2). A Machine's supervisor stays the one that started it, as above; the new `micad-supervisor` replaces the file at its path by rename, which a running supervisor does not notice.
4. Do steps 4 and 5 of The order.

The supervisors and VMMs are in `/sys/fs/cgroup/mica-supervisors` and `/sys/fs/cgroup/mica-vmm`, and the page servers of restored Machines in `/sys/fs/cgroup/mica-vmm-pages`, outside every unit, so neither the restart nor a removal of the packages stops a Machine. A removal stops and disables the package's units and leaves the Machines running until their fencing expiry; a micad installed again serves them (run in CI).


## What this does not cover

- A change to the shape of `micad.db` between two releases: the repository holds no migration. The micad of v0.4.2 reads what the one after it wrote (§Going back); no other pair was tried. A record a micad cannot read is not discarded: the Machine is Faulted with the reason, and its stored bytes stay (`daemon/internal/machine/restore.go:23`, read).
- A change of the host's kernel or of the VMM binary under running Machines. A new VMM binary applies to the next start of each Machine, and until then the new micad drives a VMM of the previous version, which the Driver checks only at Boot. A new host kernel needs a reboot, which is [recovery.md](./recovery.md) §After the host reboots.

## Going back

Put the old binaries and configuration back and start micad as above, within the same deadline. On a package host, install the previous release's packages, all of them: `apt install --allow-downgrades ./<package>_<version>_amd64.deb ...` from that release's files at `https://dl.garam.sh/mica/<version>/`, which the store never deletes; on dnf, `dnf downgrade` to the version, or `dnf install ./*.rpm` with the files; on Arch, `pacman -U` with the previous release's `.pkg.tar.zst` files. The units restart as on an upgrade, and a unit you stopped stays stopped until you start it.

Run in CI, from the release after v0.4.2 back to it and up again: the old micad reads the records the new one wrote, keeps every Machine that runs, a restored one too, starts a stopped one and serves the deadline with its last renewal number. A snapshot the new release took in the VMM version both boot is restored. One it took in a newer Cloud Hypervisor is refused, "was made by ...", and kept, and is restored after upgrading again.

Going back to v0.3.3 or earlier has two effects of its own ([ADR 0226](../architecture/adr/0226-a-restores-page-server-runs-in-a-cgroup-of-its-own-outside-the-pods-and-a-machine-that-is-ended-leaves-its-cpu-limits-first-amending-adr-0015-and-adr-0177-item-3.md)), read from the code:

- The old micad does not know the mark that has a Faulted Machine's VMM ended later, and drops it from the record. Such a Machine stays Faulted until the client stops or deletes it.
- The empty cgroups below `/sys/fs/cgroup/mica-vmm-pages` and `/sys/fs/cgroup/mica-vmm-ending` stay until the node reboots. They hold nothing.

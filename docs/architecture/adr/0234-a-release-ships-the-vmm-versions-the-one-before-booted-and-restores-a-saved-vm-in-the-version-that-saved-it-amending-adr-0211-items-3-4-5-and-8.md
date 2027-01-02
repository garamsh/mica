# ADR 0234: A release ships the VMM versions the one before booted and restores a saved VM in the version that saved it, amending ADR 0211 items 3, 4, 5 and 8

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A suspended Sandbox, a VM asleep on the node's disk, a `SandboxSnapshot`, a template and a warm pool's VM are each a snapshot of a running VMM. [ADR 0211](./0211-a-snapshot-records-the-version-of-the-vmm-its-machine-runs-in-and-upgrade-check-warns-of-the-saved-vms-a-releases-vmm-does-not-restore-amending-adr-0167-items-1-and-4-and-adr-0188-items-8-and-9.md) records the VMM's version with it and refuses one of another version, so a release that moved a VMM would lose every saved VM's memory. garamsh/mica#1364 holds such a release back until that is settled. Every release so far booted Firecracker 1.17.0 and Cloud Hypervisor 54.0.

What the two projects promise of a restore in another version, as read on 2026-12-27:

- **Firecracker** versions its snapshot format apart from its releases. A VMM loads a snapshot of its own major and of a minor no later than its own ([versioning.md](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/versioning.md), [snapshot/mod.rs](https://github.com/firecracker-microvm/firecracker/blob/main/src/vmm/src/snapshot/mod.rs)), and the encoding makes nearly every change to the saved state a new major. The format is 12.0.0 in v1.17.0 and v1.18.0 and 13.0.0 in v1.19.0 ([persist.rs](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/src/vmm/src/persist.rs), [CHANGELOG](https://github.com/firecracker-microvm/firecracker/blob/main/CHANGELOG.md)). The project calls a restore under another host kernel unstable and asks for the same CPU model ([snapshot-support.md](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md)). It patches its last two minor releases, each minor for at least six months ([RELEASE_POLICY.md](https://github.com/firecracker-microvm/firecracker/blob/main/docs/RELEASE_POLICY.md)).
- **Cloud Hypervisor** guarantees, from v54, restore from the two previous major releases into the current one, experimental features excluded, and releases a major about every six weeks ([releases.md](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/main/docs/releases.md)). It does not support the other direction ([live_migration.md](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/main/docs/live_migration.md)). v55.0 added CPUID checks that may reject a restore that worked before ([release](https://github.com/cloud-hypervisor/cloud-hypervisor/releases/tag/v55.0)).

So a newer Firecracker reads an older one's snapshot only by chance of the two releases picked, and a release of MICA that moved Cloud Hypervisor after some three months would already be outside its guarantee.

## Decision

1. **A release carries, beside the VMM it boots, each version that every release of the minor before it and the earlier patch releases of its own minor booted**, where that is another one, and restores a saved VM with the exact version that saved it. Both Drivers do the same. A VM is booted in the release's own version alone.
2. **The set is stated once per program that needs it** and checked: `restored` in `lib/release`, and the `*_RESTORES` line of each VMM's `tooling/*/fetch.sh`, which pins every version it names by digest. A test of `lib/release` fails when they differ, and `mica-pkgcheck` fails a release whose VMM packages do not carry exactly the versions `restored` names. It is empty now.
3. **The VMM's package carries them**, at `/usr/lib/mica/vmm/<name>/restores/<version>/`, named with their digests in `vmm.json` under `restores`. `mica gen micad-config` adds them to the Driver's section that names the package's binary, so a template an operator kept needs no change; where that section names another binary it says so and adds none. `vmm.json` names a version by its upstream tag, and micad is given it without the leading `v`, as the VMM reports it. A VMM's package depends on `mica` of the same release, since an earlier `mica` refuses a manifest that has `restores`. micad checks each digest at start, as it checks the binary it boots.
4. **A restore runs the version the snapshot records.** The Driver refuses, as precondition failed, a version the node does not hold, and the snapshot is kept. The restored Machine records that version, runs in that VMM until it is stopped, and is snapshotted again as of it.
5. **Runtime info lists the versions** each Driver restores beside its version (`restores`, release 18). Where ADR 0211 compares a Machine's or a node's VMM with the Driver's version, the comparison is with the version and `restores` together: what is asleep on the node's disk, the condition `mica.garam.sh/VMMReplaced`, the annotation `mica.garam.sh/vmms` and the warning of `upgrade-check`, which compares what a node's VMM saved with what the target release restores.
6. **Going back is not provided.** A release does not carry a VMM newer than its own, and neither VMM promises that direction. A snapshot the newer release's VMM saved is refused by the older one and kept, and is restored after going forward again.
7. **The host's kernel is not checked.** A release does not change it, the kernel is the operator's to move, and no rule of either project says which pairs work. It is written where the operator reads of upgrades.
8. **The pull request that moves a VMM** pins the version it leaves in `*_RESTORES`, names it in `restored`, and moves the version the end-to-end test saves with to it. It drops a version that neither a release of the minor before nor an earlier patch release of this minor booted.
9. **A version with a known vulnerability a guest could leave the VMM by is not carried**, whichever releases booted it. The release notes say first that the VMs it saved are not restored, and `upgrade-check` of that release, which compares what a node saved with what the release restores, warns of each before the upgrade. A VM already running in such a version stays in it through the upgrade, so the release notes say to start it again as well.

## Options considered

- **Restore with the new VMM and check the snapshot format's version first** (Firecracker). It tells only that the restore will fail, which the VMM tells too, and every format change would still lose every saved VM.
- **Rely on Cloud Hypervisor's two-major guarantee** and restore with the new binary. It saves a binary, but the guarantee runs out about three months after a version is pinned, excludes experimental features, and leaves the two Drivers with different rules.
- **Restore, and on a failure boot the VM cold.** The memory is what a saved VM is for.
- **Re-save every snapshot under the new VMM at the upgrade.** It needs the old VMM on the node anyway, and every saved VM restored during an upgrade.
- **Carry one earlier version and no list.** A patch release inside a minor can move a VMM twice from what the previous minor booted.

## Consequences

- A release that moves a VMM grows by that binary, about 4 MB for Firecracker and 7 MB for Cloud Hypervisor before compression.
- The Driver of the new version drives the old VMM too. An API change between the two has to be handled in the Driver, and the end-to-end test is where it shows.
- A VM restored after an upgrade keeps the old VMM. The release after does not carry it, so a VM that was never started again since is refused there once it is saved, and `upgrade-check` of that release names it. Starting it again moves it.
- A release that moves a VMM for a fix that item 9 does not cover leaves the old one on nodes that restore with it, for as long as releases carry it, and longer for a VM still running in it. That reaches new users of a node too: a warm pool's member asleep on the disk since before the upgrade wakes in the old VMM, and so does each Sandbox restored from a `SandboxSnapshot` taken before it. A template is made again in the new one.
- A template is remade after a VMM moves, as before, since its key names the Driver's version.
- Nothing changes in what a node does until a release moves a VMM.

## Signs the decision was wrong

- A VMM's new version cannot be driven through the same calls as the old one without a second Driver.
- Operators keep VMs running across two VMM moves and lose them at the second.
- A restore in the same VMM version fails after an upgrade, for something else the release changed.

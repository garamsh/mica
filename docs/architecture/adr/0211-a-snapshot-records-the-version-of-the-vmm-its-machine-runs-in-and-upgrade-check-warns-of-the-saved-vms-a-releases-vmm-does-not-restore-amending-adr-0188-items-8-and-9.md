# ADR 0211: A snapshot records the version of the VMM its Machine runs in, and upgrade-check warns of the saved VMs a release's VMM does not restore, amending ADR 0188 items 8 and 9

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A restore takes a snapshot only of the Driver name, VMM version and CPU model the node has ([driver.md](../driver.md)). Two things made that check less than it says:

- A VM keeps the VMM process it was started in through an upgrade of the daemon, but its snapshot recorded the version the new daemon ships. A VM started before an upgrade that changed the VMM and suspended after it passed the check and was handed to a VMM of another version.
- Nothing told the operator, before an upgrade, that a release changes a VMM's version, though every VM saved on the nodes is then refused. [ADR 0188](./0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md) item 8's `upgrade-check` did not read it, since no VMM's version was on the cluster.

Restoring across VMM versions is garamsh/mvmd#1364 and not decided here.

## Decision

1. **A Machine's record holds the version of the VMM it runs in**, set at each start and each restore to the Driver's, which the Driver has just checked the VMM answers. A snapshot records that version, so the restore's check refuses a VM of another VMM.
2. **A record without a version is of the version every earlier release shipped**, Firecracker 1.17.0 or Cloud Hypervisor 54.0, which each Driver states as a constant of its own that a change of its version does not move. That is a fact and not a guess: `git log -G'const Version = ' -p` over the two Drivers shows each version written once and never changed before this decision, and Boot refuses a VMM of any other.
3. **`lib/release` holds the VMMs' versions**, which the Drivers are built on and `mvmctl` compares, so a release has one statement of them.
4. **`mvm-node` writes the VMM of each of its handlers on its Node**, in the annotation `mvmd.garam.sh/vmms`, with its own release, at start and when it changes. It writes through the Node's status, which it may patch already.
5. **`upgrade-check` warns of each node and handler whose VMM the target release ships at another version**, naming the Suspended Sandboxes, the VMs asleep on the node's disk and the `SandboxSnapshot`s saved there, and what the operator can do. `suspend-node` gives the same warning before it suspends any Sandbox, taking the release of its own `mvmctl` for the target and naming the Sandboxes it is about to suspend too.
6. **What cannot be told is said, with why**: a node agent that wrote no annotation, an annotation another release's node agent left behind, a handler whose mvmd did not answer, or an `mvmctl` of another release than the target, which knows only its own release's VMMs.
7. **Both are warnings and leave the exit code as it is.** ADR 0188's exit 1 means the upgrade is out of order, outside the window or not readable, each of which the operator can put right and run again. A changed VMM cannot be put right, so a refusal would stand against every release that carries a VMM's security fix; and every cluster of a release before this one would be refused for an annotation it cannot have.

## Options considered

- **Refuse to snapshot a Machine whose record has no version**, as one without a kernel digest is. Every VM running through the upgrade to this release would lose its memory at the reboot `suspend-node` is for, for a version that is known.
- **Record no version for it.** The restore's check then refuses the snapshot, with the same loss.
- **Ask the VMM its version at each snapshot.** It is as true and needs no record, but adds a call to every Driver for a value that does not change while a VMM runs.
- **Have `upgrade-check` read the target's `mvm-node` image.** It would work from any `mvmctl`, and would need the registry and its credentials where the check needs only the cluster.
- **A Node condition.** Its message is for a person; the versions are read by a program.

## Consequences

- A VM started before an upgrade that changes the VMM and suspended or put to sleep on disk after it is refused at its restore with the two versions named, where before the VMM decided. `mvm-node` still moves such a VM to the disk when it is idle, so its memory is lost at its next use. This does not happen while no release changes a VMM's version, which garamsh/mvmd#1364 holds.
- `suspend-node` cannot tell that case beforehand: the node's annotation names the VMM the node agent ships, and nothing on the cluster names a running VM's. `upgrade-check` says it before the chart is upgraded.
- A change of a VMM's version is a change of `lib/release`, and `unrecordedVersion` of the Driver stays as it is.
- The daemon imports `lib/release`.

## Signs the decision was wrong

- Operators pass over the warning and lose saved work, so it has to be a refusal with a flag to go on.
- A release changes a VMM's version and a cluster still holds Machine records without one from a build whose VMM was another, such as a fork's.

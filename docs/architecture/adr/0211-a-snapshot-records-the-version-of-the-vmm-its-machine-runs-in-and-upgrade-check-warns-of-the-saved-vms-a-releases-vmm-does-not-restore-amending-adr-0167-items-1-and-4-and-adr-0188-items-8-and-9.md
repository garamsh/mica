# ADR 0211: A snapshot records the version of the VMM its Machine runs in, and upgrade-check warns of the saved VMs a release's VMM does not restore, amending ADR 0167 items 1 and 4 and ADR 0188 items 8 and 9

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
3. **Inspect and List of the runtime API report that version** of a Running or Paused Machine, as `vmm_version` beside the Driver's (release 15).
4. **`mvm-node` does not move a VM to the disk whose snapshot its node would refuse**: one whose `vmm_version` is not the Driver's version stays paused in memory, past `--disk-after` and while the wake reserve is short, and is logged once. This amends [ADR 0167](./0167-a-vm-asleep-on-the-nodes-disk-is-a-snapshot-whose-machine-is-ended-its-pod-memory-request-shrinks-in-place-and-a-wake-restores-at-once-on-the-nodes-wake-reserve-while-the-grow-is-asked.md) items 1 and 4. A suspend or a `SandboxSnapshot` that is asked for is not held back.
5. **It writes such a VM on its Sandbox**, as the condition `mvmd.garam.sh/VMMReplaced`, whose message names both versions, in the write that reports the guest's health. `suspend-node` names each such Sandbox before it suspends it.
6. **`lib/release` holds the VMMs' versions**, which the Drivers are built on and `mvmctl` compares, so a release has one statement of them.
7. **`mvm-node` writes the VMM of each of its handlers on its Node**, in the annotation `mvmd.garam.sh/vmms`, with its own release, at start and every 5 minutes, so a Node made again or an annotation removed gets it back; the API server stores nothing for a patch that changes nothing. After a start it writes nothing until every handler has answered, asking every 5 seconds, so what the Node carries is not replaced by less; after a minute it writes what it has, a handler that has not answered being there without a VMM. It writes through the Node's status, which it may patch already.
8. **`upgrade-check` warns of each node and handler whose VMM the target release ships at another version**, naming the Suspended Sandboxes, the VMs asleep on the node's disk and the `SandboxSnapshot`s saved there, and what the operator can do. `suspend-node` gives the same warning before it suspends any Sandbox, taking the release of its own `mvmctl` for the target and naming the Sandboxes it is about to suspend too.
9. **What cannot be told is said, with why**: a node agent that wrote no annotation, an annotation another release's node agent left behind, a handler whose mvmd did not answer, though no VM is saved there, a list the caller may not read, or an `mvmctl` of another release than the target, which knows only its own release's VMMs. None of these stops either command.
10. **All of these are warnings and leave the exit code as it is.** ADR 0188's exit 1 means the upgrade is out of order, outside the window or not readable, each of which the operator can put right and run again. A changed VMM cannot be put right, so a refusal would stand against every release that carries a VMM's security fix; and every cluster of a release before this one would be refused for an annotation it cannot have.

## Options considered

- **Refuse to snapshot a Machine whose record has no version**, as one without a kernel digest is. Every VM running through the upgrade to this release would lose its memory at the reboot `suspend-node` is for, for a version that is known.
- **Record no version for it.** The restore's check then refuses the snapshot, with the same loss.
- **Ask the VMM its version at each snapshot.** It is as true and needs no record, but adds a call to every Driver for a value that does not change while a VMM runs.
- **Have `upgrade-check` read the target's `mvm-node` image.** It would work from any `mvmctl`, and would need the registry and its credentials where the check needs only the cluster.
- **Have mvmd refuse a snapshot it would not restore.** It would hold back the one a person asks for too, which can still be of use once garamsh/mvmd#1364 is settled.
- **A Node condition.** Its message is for a person; the versions are read by a program.

## Consequences

- A VM started before an upgrade that changes the VMM and suspended after it is refused at its restore with the two versions named, where before the VMM decided.
- Such a VM keeps its memory on the node for as long as it lives, so after an upgrade that changes a VMM fewer VMs can leave memory and the wake reserve can stay short, until each has been restarted.
- An Infeasible grow (ADR 0167 item 4) still makes a Sandbox `Suspended`, whatever its VMM. A VM is on that path only after a wake from the disk, which starts it in the node's VMM, so it meets this only when the node is upgraded between the wake and the grow.
- `suspend-node` learns of a replaced VMM from a node agent of this release or later, up to one report, 5 seconds, after the node agent starts. A node agent gone back to from before the condition leaves it standing on the Sandboxes that carry it, and `suspend-node` still names them ([cluster-upgrade.md](../../operations/cluster-upgrade.md) §Going back).
- A change of a VMM's version is a change of `lib/release`, and `unrecordedVersion` of the Driver stays as it is.
- The daemon imports `lib/release`.

## Signs the decision was wrong

- Operators pass over the warning and lose saved work, so it has to be a refusal with a flag to go on.
- A release changes a VMM's version and a cluster still holds Machine records without one from a build whose VMM was another, such as a fork's.

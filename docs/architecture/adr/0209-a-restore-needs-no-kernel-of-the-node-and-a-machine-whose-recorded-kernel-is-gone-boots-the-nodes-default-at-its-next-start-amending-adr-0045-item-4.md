# ADR 0209: A restore needs no kernel of the node, and a Machine whose recorded kernel is gone boots the node's default at its next start, amending ADR 0045 item 4

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0045](./0045-a-node-offers-named-kernels-a-machine-records-the-name-it-is-created-with-and-a-restore-matches-the-recorded-digest.md) item 4 has a restore require an offered kernel with the digest the snapshot recorded. A release's node image carries one kernel, so an upgrade that changes the kernel refuses every snapshot taken before it. On garam-dev on 2026-12-22 a VM booted under v0.1.0-dev.18 was saved by `mvmctl cluster suspend-node`, its node rebooted, and its Pod never started: the snapshot's kernel was one "which the node does not offer". The guest kernel had changed between v0.1.0-dev.20 and v0.1.0-dev.21.

Nothing in a restore, or in the life of the Machine it makes, reads the kernel file:

- **Firecracker v1.17.0** keeps the boot source in the snapshot's state and, on a load, copies it into the VM's configuration without opening it (`src/vmm/src/persist.rs`, `src/vmm/src/builder.rs`).
- **Cloud Hypervisor v54.0** keeps the payload's paths in the snapshot's `config.json`. A restore opens the initramfs, which [ADR 0027](./0027-a-restored-vmms-root-holds-the-boot-files-its-vmm-opens-on-restore.md) binds, and opens the kernel only in a build with the `tdx` feature, which is not a default one; it loads the payload only where there is no snapshot (`vmm/src/vm.rs`).
- **A guest reset** makes Cloud Hypervisor create the VM again from its configuration, which would open the kernel (`vm_reboot`, `vmm/src/lib.rs`). mvmd never lets a guest reboot in its VMM: the supervisor ends the VMM at the reset ([ADR 0026](./0026-the-supervisor-ends-a-vmm-whose-event-pipe-reports-a-guest-reset.md)), and the Machine is Stopped.
- **A restart** is a stop and a start, which boots a kernel the node offers. A container's restart in a Pod's VM starts no VM. A later snapshot, and a restore of it, write and read memory, state and disk.

A restored VMM's root has held no kernel since ADR 0027, so each restore made so far ran without one.

## Decision

1. **A restore does not require the node to offer the snapshot's kernel.** The kernel the guest runs is in the snapshot's memory. The Driver's name and version and the CPU model are compared as before. A snapshot that records no digest is still refused, since the restored Machine could not say which kernel it runs.
2. **The restored Machine's digest is the snapshot's**, until its next start. `kernel_digest` reports the kernel in the guest's memory, so a snapshot taken before that start records the same digest, and one taken after it records the digest of the kernel the start booted.
3. **The restored Machine's kernel name is what its next start boots.** Where the node offers the digest, it is the name ADR 0045 item 4 chose. Where it does not, it is the node's default.
4. **A template snapshot's key holds the digest of the handler's default kernel.** A template is made again when the kernel changes, since its restore is no longer refused and would give new Sandboxes the kernel of before the upgrade.

This holds for every restore, since each is the runtime API's Restore Machine: a VM asleep on the node's disk, a Suspended Sandbox, a `SandboxSnapshot`, a template and a warm pool's VM.

## Options considered

- **Carry the previous release's kernels in the node image.** The image would grow by a kernel for each one in the window, and a snapshot older than the window would still be refused, for a file nothing reads.
- **Keep the kernel file in the snapshot.** It would let a restarted Machine boot its old kernel. A kernel's fixes would then never reach a Machine that is restarted.
- **Keep the recorded name where the node still offers it for another file.** A Machine created with a name other than the default would stay on that name. The name then says nothing about the kernel the snapshot holds, and the restore is judged by the digest alone, so the default is taken. On a node that offers one name the two are the same.

## What this amends

- ADR 0045 item 4: "Restore requires an offered kernel with the recorded digest" no longer holds, and its choice among names applies only where the digest is offered. The rest of item 4 stands.
- [ADR 0172](./0172-a-template-snapshot-is-made-once-per-node-by-the-node-agent-booting-the-template-in-a-machine-of-its-own-and-a-restore-from-it-gives-the-guest-a-new-hostname-and-machine-id-and-a-warm-pools-vm-waits-on-the-nodes-disk.md) item 3: the template's key also holds the default kernel's digest.

## Consequences

- A node's upgrade to another guest kernel strands no snapshot. A change of the VMM's version or of the CPU model still does.
- A guest runs the kernel it was saved with until it is restarted, however many upgrades pass, so a fix in the guest kernel reaches a workspace at its next cold start only. `kernel_digest` says which kernel each Machine runs.
- A restart after a restore can change the kernel under a workspace.
- Every template snapshot is made again once at the upgrade that carries this decision.

## Signs the decision was wrong

- A restored guest fails for a file of its kernel that the node no longer has.
- A later release of a VMM opens the kernel on a restore.
- Workspaces run for months on a kernel with a known fault because nothing restarts them.

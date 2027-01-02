# ADR 0243: A Machine's shared memory is made anew at each start and restore, its record and snapshots keep only the size, and a node has it only by its configuration

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0214](./0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md) item 2 has a guest's pixels cross in memory the guest and the host both map. It does not say when a Machine has that memory or what becomes of it.
- A VMM's saved state holds the device and not its bytes, and a VMM refuses to restore over a file of another size.
- The root of a VMM shows no mount made after the VMM started. A `micad` in a container loses its mounts with the container, while the VMMs go on.
- The memory is the host's and not the Machine's: it is counted to `micad` and lies outside the memory the Machine was given.
- A reader holds a descriptor, and the kernel keeps a file's memory until the last descriptor is closed, also after the file was removed.
- What a `micad` that ended left in the directory is unmounted and removed at the next start. A node can run more than one `micad`.

## Decision

1. **Memory lasts one run.** Each start and each restore makes a new, empty file, and it is freed when the VMM ends. A Machine's record and its snapshots keep the size alone, and a restore makes that size and no other. A detach and an attach give one run another memory, and `OpenSharedMemory` names both the run and the memory.
2. **It is attached and detached by calls of its own**, in any state but Paused and Faulted, as a layer is. A start gives it before the guest's boot description.
3. **A node has it only where its configuration has a `shared_memory` section**, which names a directory and the most bytes for all Machines together. The memory the node reports is less by that. Without the section no VMM is given a directory, and `micad` refuses to start while a Machine's record has shared memory, since nothing would free it.
4. **What a reader still holds counts against the limit**, of a run that ended or of a memory that was detached, until the reader lets go. It holds up no start and no attach while there is room for both; without room they are exhausted.
5. **The directory is one `micad`'s.** It holds the state directory of its `micad` as a mark, and a lock while that one runs. `micad` refuses to start on a directory another one marked or runs with, and on one that has no mark and is not empty.
6. **`micad` never makes a file the guest does not see.** A directory is made only for a VMM that is about to start. Where `micad` finds none for a Machine that runs, the calls answer that the Machine must stop and start.
7. **A Machine gets it only in a VMM of a version the Driver names, and with a Guest Agent that serves `shared-memory/v1`**, both checked before the device is attached. The version is that of the VMM the Machine runs in, which can be older than the node's.

## Consequences

- A reader gets a whole picture after every start, wake and copy, since nothing of the one before is there.
- A copy of a Machine never shares memory with the one it was copied from.
- A reader that never closes its descriptors keeps Machines from being given shared memory once the limit is reached. The memory of the host beyond the limit is not at stake.
- To turn the feature off, an operator detaches the memory from each Machine first.
- An operator sets aside memory for the most the drivers may use, also while none is on.
- A `micad` in a container needs the directory on a mount that propagates to the host. Without it, an upgrade of the node takes the shared memory of the Machines that run until they stop and start.

## Signs the decision was wrong

- Making the file, whose pages are all taken at once, is a large part of a wake.
- Nodes hold much memory back for drivers that are seldom on.

## Options considered

- **Keep the bytes in the snapshot.** The first frame after a wake is drawn anew either way, and each snapshot would grow by the whole memory.
- **Give each Machine the memory at Create.** A plugin with a driver can be turned on while the computer runs, and most Machines have none.
- **Count the memory to the Machine's own cgroup.** The kernel counts a page to the process that first takes it, which is `micad`; a process in the Machine's cgroup would have to make the file.
- **Leave what a reader holds out of the limit.** Each restart of a Machine could add the whole memory again, and the limit would bound nothing.
- **Refuse an attach while a reader has the memory of before.** A ticket nobody used would hold up a Machine for ten seconds, and a reader for as long as it likes.
- **Reach the lost mount through the VMM's own root.** `micad` would follow paths in a root whose process a guest may have taken over.

# ADR 0181: A snapshot carries the order its guest first touched its memory pages, recorded by the page server on a template boot's restore, and a lazy restore resolves those pages ahead of the guest, amending ADR 0172 item 3

> Status: proposed
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1093, the sixth step of [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 17: a lazy restore reads the snapshot's blobs "first the pages the template's boot touched" (item 2). Since [ADR 0177](./0177-a-firecracker-restore-maps-guest-memory-through-userfaultfd-served-from-the-snapshots-chunk-blobs-by-a-page-server-the-supervisor-starts-confined-as-the-vmm.md) a Firecracker restore answers every page with a fault, so the guest's first request after a restore waits on each page it touches in turn, each a round trip through the page server. A workspace's own recorded working set (REAP) stays the next version (item 18, garamsh/mica#1082).

Facts that shape where the list comes from:

- A template's Machine boots cold, through no userfaultfd, and its snapshot's memory file holds every page that boot wrote; the stored chunks are already "what the boot touched", so they order nothing.
- What a restore needs first is what the guest touches between the load and its readiness, which only a page server sees, and only on a restore.
- A snapshot is named by its manifest's digest (ADR 0150, ADR 0118 item 8), which the node agent records for a template; a list added to a snapshot after it exists would rename it.
- Firecracker's handshake carries the regions and the descriptor only; the supervisor starts the page server with three arguments (ADR 0177 item 3), and its run directory is in the page server's root.

Candidates weighed, for where the list is recorded:

- **A restore of the template's boot snapshot, with a new identity, recorded by the page server, snapshotted again once ready** — chosen. The template's snapshot is the second one, so it carries its list from the start and keeps one name.
- **The first Sandbox restored from the template snapshot.** Its list could reach the template snapshot only by changing a snapshot already named by its digest, or as a separate artifact referring to it, which item 2 does not ask for.
- **Every restore records, and every snapshot carries what its Machine touched.** That is each workspace's working set, item 18's next version.
- **Reading which of the VMM's pages are resident at the template's snapshot.** Every page the boot wrote is resident, so it orders nothing either.

## Decision

1. **A page list is a state file of the snapshot.** It is the eight bytes `micapg01`, then one offset into the memory file per page, a little-endian uint64 that is a multiple of 4 KiB, in the order the guest first touched them, at most 262,144 offsets (1 GiB of 4 KiB pages). The Firecracker Driver returns it from Snapshot as `snapshot.pages`, a third file beside the state and memory files when the Machine has a list, so it is a blob of the snapshot's artifact like the other two and is unpacked for a restore like the state file.
2. **A lazy restore given a list fetches its pages ahead.** DescribeRestore takes the list as an optional third file and has the supervisor link it into the run directory as `memory.pages` (ADR 0042's run files). The page server reads it while the VMM loads the snapshot, refusing a list that is not one, or one behind a link, and after the handshake resolves the list's pages in its order from a goroutine of its own, each with what a fault there would get (the chunk's bytes after its digest is checked, or the zero page), while the fault loop goes on. A page a fault resolved first is resolved again as done (`EEXIST`), a range the VMM removed is left to the fault loop, an offset no region maps is passed over, and a page it cannot read stops the fetching, never the guest. A restore that is not lazy (no userfaultfd, Cloud Hypervisor) is given no list.
3. **A restore with a new identity from a snapshot with no list records.** DescribeRestore is told by `BootSpec.NewIdentity` that the restore gives the guest a new identity (ADR 0172), which only making a Machine from a template does; a wake keeps its identity. For such a restore without a list it links the memory file's index into the run directory as `memory.record`, which the page server takes as the request to record: it writes a fresh list at `memory.touched` with each page a fault first reaches, buffered and flushed whenever no fault is queued, which the page server now waits for in `poll` on a descriptor it makes non-blocking.
4. **A snapshot carries the Machine's list.** Snapshot carries `memory.pages` when the restore was given one, else `memory.touched` when it asked for a recording, opened without following a link and written anew from the offsets it was read as, since the run directory is the VMM's user's. A list that is not one, or that holds no page, is dropped and the snapshot is taken without it. A Machine made from a template snapshot with a list so carries the template's list into its node-disk snapshots, whose wakes fetch the template's boot pages first.
5. **The node agent records a template's boot.** `make` snapshots the booted template as `template-<key>-boot`, ends its Machine, restores that snapshot into it with the hostname `template-<key>`, waits for every probe to pass again and snapshots it as `template-<key>`, the template's snapshot, then deletes the boot's. A step that fails keeps the boot's snapshot as the template's, which restores without a list; both identifiers are the template's while it is made, so the reclaimer (ADR 0176) leaves them alone.

## Consequences

- A template's snapshot costs one more restore, wait for readiness and snapshot when it is made, once per template per node, on Cloud Hypervisor too, whose snapshot then carries no list.
- A Machine restored lazily from a template snapshot has its template's boot pages resolved ahead of its faults; a node-disk wake of it, the same pages.
- A Machine restored with a new identity from a snapshot with no list, such as one made by a template snapshot from before this decision, records until its next snapshot, which carries its first 262,144 touches.
- The page server writes into the run directory, beside its socket, only `memory.touched`.

## Signs the decision was wrong

- mica-bench shows no shorter time to the first response with the list than without it, on a node's local disk.
- The fetching ahead delays faults: guests restored with a list stall more than without one.
- The list of a template's boot holds most of its stored memory, so fetching it is reading the whole memory file again.

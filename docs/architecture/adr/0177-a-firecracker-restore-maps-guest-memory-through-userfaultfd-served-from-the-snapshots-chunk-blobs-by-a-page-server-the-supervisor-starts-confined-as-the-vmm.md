# ADR 0177: A Firecracker restore maps guest memory through userfaultfd, served from the snapshot's chunk blobs by a page server the supervisor starts confined as the VMM

> Status: proposed
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1092, the fifth step of [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 17: a restore reads none of the guest's memory it does not touch (item 2, "Lazy memory and pre-read"). Until now a restore had the Snapshot Store unpack every state file whole from its 4 MiB chunks ([ADR 0150](./0150-a-machine-snapshot-is-stored-as-an-oci-artifact-of-4-mib-chunks-in-the-nodes-image-layout-unpacked-once-for-a-restore-and-named-to-clients-by-its-manifest-digest.md)), the memory file included, before the VMM started, so a restore's first one read and wrote the whole memory once more on the node's disk.

What Firecracker v1.17.0 offers (`docs/snapshotting/handling-page-faults-on-snapshot-resume.md`, `src/vmm/src/persist.rs`):

- `PUT /snapshot/load` takes `mem_backend` `{"backend_type": "Uffd", "backend_path": <socket>}`. Firecracker maps the guest's memory anonymously, makes a userfaultfd that requires `UFFD_FEATURE_EVENT_REMOVE`, registers the regions with it, connects to the socket and sends, in one message, the regions as JSON (`GuestRegionUffdMapping`: `base_host_virt_addr`, `size`, `offset` in the memory file, `page_size` in bytes and the deprecated `page_size_kib`, also in bytes) with the descriptor. Nothing else crosses the socket.
- On Linux 6.1 and later it makes the userfaultfd from `/dev/userfaultfd`, which "is managed by file system permissions".
- If the handler ends, the guest's memory "will simply revert to anon-mem behavior", silent zeros; a balloon's `MADV_DONTNEED` arrives as `UFFD_EVENT_REMOVE`, and a fault there afterwards must be answered with zeros.

Candidates weighed, for who serves the pages:

- **A page server of ours, started by the supervisor before the VMM, confined by [ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md)'s steps, reading the chunk blobs themselves** — chosen.
- **The handler inside mica.** micad would hold a userfaultfd of every restored VMM and would read a guest's memory with micad's rights; a micad restart would leave every lazy guest faulting on zeros.
- **The handler inside the supervisor process.** The supervisor runs privileged, so a fault in parsing what the VMM sends would be one in a root process; ADR 0015 confines the VMM precisely because what crosses from it is untrusted.
- **Serving the unpacked memory file through userfaultfd.** It keeps the whole-file unpack this step is for removing.

## Decision

1. **The store gives the memory file as its chunk index.** `SnapshotStore.Get` takes the names of the state files a Driver reads chunk by chunk (`DriverInfo.IndexedState`). Such a file is not unpacked: beside where it would be, with `.chunks` appended, the store writes its `StateIndex` (its length, and each stored chunk's offset, length, SHA-256 and blob path, in order), mode 0444, and makes each of those blobs 0444. The other state files and the root disk are unpacked as before, each entry made when it is missing, so one unpacked directory serves either way of asking.
2. **The Firecracker Driver serves memory lazily wherever the node has `/dev/userfaultfd`.** micad passes the device in the Driver's configuration when it is a character device; the Driver then names its memory file in `IndexedState`, and DescribeRestore takes the state file and the index, binds only the state file, adds the device to the VMM's device nodes and describes a page server: the index and its chunks' host paths. Restore waits for the page server's socket to appear in the run directory, without connecting to it, and loads with the `Uffd` backend at `/run/memory.sock`. A node without the device restores from the unpacked file as before.
3. **The page server is the supervisor's own executable, confined as the VMM is.** The supervisor starts `micad-supervisor serve-memory` before the VMM through the same confinement (ADR 0015): the Machine's user, a new mount namespace whose root holds read-only only the index at `/snapshot/memory.chunks` and each chunk at `/snapshot/chunks/<sha256>`, and the run directory; no device node; a network namespace of its own; no capabilities, `no_new_privs`, Landlock and the seccomp baseline; the VMM's cgroup, whose limits the Driver raises by 16 tasks and 64 MiB for it. The supervisor refuses a chunk not named by a SHA-256 in lowercase hex or named twice, and a socket not directly in the run directory, and hashes no chunk at the start. `StartRequest.page_server` carries it, an addition.
4. **The page server answers each fault with its whole page.** It listens under a temporary name and renames the socket into place once listening, takes one connection and removes the socket, and requires exactly one descriptor with regions that are aligned to their page size (a power of two of at least 4 KiB) and end inside the memory file. A fault is answered with `UFFDIO_COPY` of the page's bytes, or `UFFDIO_ZEROPAGE` where no chunk is stored (a copy of zeros on huge pages, which take no zero page) or the VMM removed the range. A chunk is opened and checked whole against its digest the first time a fault reaches it, so no page of a damaged chunk reaches the guest and a chunk no fault reaches is never read. A fault outside every region, or a chunk that cannot be read or does not match, ends it.
5. **The namespace ends with the page server.** Whatever ends it while the VMM runs, the supervisor ends the namespace, as it does when virtiofsd ends ([ADR 0110](./0110-a-machine-on-a-single-host-has-one-host-directory-attached-through-a-virtiofsd-of-its-own-that-sees-only-that-directory.md)), since the guest would otherwise read zeros.

Pre-read of the pages a template's boot touched (item 17's next step) and Cloud Hypervisor's own on-demand restore (#1105) are not part of this decision.

## Consequences

- A restore no longer writes the memory file to `unpacked/`; the first restore of a snapshot reads only the chunks its guest touches, each once whole for its digest.
- The chunk blobs of a memory file are readable to every user from the moment a restore indexes them; the blobs directory stays 0700, so only a bind of the file reaches one, and a blob shared with another file holds the same bytes.
- The page cache of the chunks the page server reads is charged to the VMM's cgroup and reclaimed under its `memory.max`.
- A Machine restored lazily depends on the page server for its life; a page server that ends ends the Machine.
- Each restore binds one file per stored chunk, 1,024 for 4 GiB of touched or untouched stored memory.

## Signs the decision was wrong

- mica-bench shows a lazy restore's time to first response no better than the unpacked one's on a node's local disk.
- Guests restored lazily stall on faults under load, so a single thread answering faults is too few.
- The number of binds makes the page server's start a visible part of a restore.

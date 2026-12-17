# ADR 0150: A Machine snapshot is stored as an OCI artifact of 4 MiB chunks in the node's image layout, unpacked once for a restore, and named to clients by its manifest digest

> Status: accepted
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 8 makes a snapshot an OCI artifact, local first: a manifest of our `artifactType`, a config blob, and fixed-size memory and disk-difference blobs named by digest, in an OCI Image Layout directory on the node, replacing the directory of files per snapshot that [ADR 0031](./0031-the-snapshot-store-publishes-a-snapshots-state-files-owned-by-mvmd-and-read-only.md) published and the file beside the disks of [ADR 0056](./0056-a-node-local-disk-is-snapshotted-into-a-file-beside-the-disks-and-a-new-disk-is-created-from-a-snapshot.md). garamsh/mvmd#878 asks for the format and the store in the daemon, with the runtime API naming a snapshot by its manifest digest. What ADR 0118 leaves open is the chunk size, what a Driver's opaque state files become, how a restore reads chunks while the VMMs read whole files, how a digest and a client's identifier relate, and what becomes of the snapshots a node already holds.

## Decision

1. **The layout.** `snapshots/` of the state directory is an OCI Image Layout: `oci-layout`, `index.json` and `blobs/sha256/`, beside which the store keeps `staging/` and `unpacked/`. Each snapshot is an image manifest of `artifactType` `application/vnd.garam.mvmd.snapshot.v1`, the format's version, named in the index by its identifier as `org.opencontainers.image.ref.name`. Its config blob, `application/vnd.garam.mvmd.snapshot.config.v1+json`, is the snapshot's record: the VMM and its version, the CPU model, the kernel, the disks, the run configuration, and each file's name and length.
2. **Chunks.** Every file is cut at 4 MiB offsets. The Driver's state files, the guest's memory among them, are layers of `application/vnd.garam.mvmd.snapshot.state.chunk.v1`, the root disk's of `application/vnd.garam.mvmd.snapshot.disk.chunk.v1`, each annotated with its file and offset. A chunk of zeros is not stored, and only the data extents a file reports are read. A blob already there is not written again, so a snapshot stores only the chunks that differ from what the node holds: that is the disk difference, taken against every snapshot on the node rather than a named parent.
3. **Visibility and removal.** Blobs are written before the manifest is indexed, and the snapshot exists from one write of `index.json`. A Remove takes it out of the index and deletes each blob no indexed snapshot and no Put in progress holds, so a blob shared with another snapshot stays. `New` deletes what a crash left: staging, unindexed blobs and unpacked files.
4. **Restore unpacks once.** A VMM restores from whole files, so the first Get of a snapshot unpacks its files into `unpacked/<manifest digest>/`, each chunk checked against its digest and the whole published by one rename, and later restores of it read the same files until it is removed. A chunk, a config or a manifest whose bytes do not match its digest is refused, and the restore fails. Lazy memory (ADR 0118 item 2) will read the blobs directly instead.
5. **The digest is the reference.** Snapshot answers the manifest's digest, List snapshots reports it, and Restore Machine and Delete snapshot take `snapshot_digest` alone or beside `snapshot_id`. A digest alone is resolved to its snapshot when the call is made; with an identifier, a snapshot of another digest is a failed precondition. The identifier stays, since a client chooses it before the snapshot exists (runtime-api.md §Identity). The fields are additions, so the version stays `v1alpha2`.
6. **The snapshots a node holds are taken in.** `New` puts each directory of the earlier form into the layout and deletes it, so an upgraded node keeps its snapshots. A Put no longer moves the Driver's state files: it reads them and deletes them once the snapshot is indexed, so `snapshots/` need not share the run directories' file system and the node no longer checks it.

## Consequences

- A snapshot of a running Machine reads its memory and its root disk's data extents while the guest is paused, and writes only the chunks the node lacks; a template restored many times shares its chunks with every snapshot made from it.
- A restored snapshot is on disk twice, as blobs and unpacked, until it is deleted, which List snapshots counts in `size_bytes`; a blob two snapshots share is counted in each.
- Any OCI tool reads a snapshot from the layout; the blobs are 0600 and the directory 0700, so only the daemon's user and root do.
- The Guest Agent's version is not in the config: the daemon records none, and it joins the record when the version negotiation of ADR 0118 item 12 records it.

## Signs the decision was wrong

The memory written twice by a restore, or the time to unpack it, is more than template restore accepts before lazy memory lands. 4 MiB chunks share too little between snapshots, or too many blobs slow a listing. A client needs a snapshot's identifier to be its digest.

## Options considered

- **The identifier as the only reference.** Kept beside the digest, not alone: a digest names content and lets a caller check what it restores, which ADR 0118 asks for.
- **Unpack for each restore and delete after.** Rejected: the VMM's files are bound into its root for its life, and a template restore would unpack the same memory each time.
- **Chunks compressed.** Left to garamsh/mvmd#1106, as the issue says.

## Notes

- 2026-12-16 (garamsh/mvmd#1153): the version negotiation of ADR 0118 item 12 now records the Guest Agent, so the config holds it as `guest_agent`, its version and the features it and the daemon both serve, and a restored Machine keeps it, since the snapshot's memory holds that agent. A config written before has none, and its restored Machine reports no agent.

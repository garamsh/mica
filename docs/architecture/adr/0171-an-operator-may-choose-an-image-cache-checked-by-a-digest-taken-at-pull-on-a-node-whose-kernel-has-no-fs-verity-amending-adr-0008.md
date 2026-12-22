# ADR 0171: An operator may choose an image cache checked by a digest taken at pull, on a node whose kernel has no fs-verity, amending ADR 0008

> Status: accepted
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0008](./0008-fs-verity-on-the-host-guards-every-read-of-a-machineimage.md) has the host kernel check every read of a MachineImage with fs-verity, and micad refuses to start where its image cache cannot hold verity files. [ADR 0087](./0087-a-desktop-hosts-image-cache-is-an-ext4-with-fs-verity-in-a-file-the-micad-package-turns-ipv4-forwarding-on-and-the-host-check-names-why-landlock-abi-6-is-missing.md) gives a host whose file system lacks the `verity` feature an ext4 with it in a file; that still needs a kernel built with `CONFIG_FS_VERITY`.

The test cluster's bot nodes ([ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 1) run Talos v1.13.8. Infra Lead (Ian) read their `/proc/config.gz` on 2026-12-17 (garamsh/aurora#1125): `CONFIG_FS_VERITY` and `CONFIG_DM_VERITY` are both off and no `dm_verity` module ships; `CONFIG_BLK_DEV_LOOP`, `CONFIG_BLK_DEV_DM` and ext4 are present. micad's state directory there is a Talos user volume, `/var/mnt/mica-state`, ext4 without `verity`. Building our own Talos kernel would change the image of every node of the cluster, and an organization's cluster (ADR 0120) may be the same. Without a second mode, micad cannot start on these nodes at all.

## Decision

1. **fs-verity stays the default and the only mode chosen without the operator.** With no setting, micad behaves as ADR 0008 says, refusing to start where the image cache cannot hold verity files.
2. **A second mode, `digest-at-pull`, chosen only by the operator.** The daemon's configuration gains `image_store.integrity`: `"fs-verity"` (the default) or `"digest-at-pull"`. There is no value that turns the check off.
3. **What `digest-at-pull` does.**
   - **At pull** (ADR 0008's step 7), Seal measures the SHA-256 of the whole EROFS file once, after the converter's VMM has ended and the file is truncated; that digest is the image's root hash in place of the fs-verity digest, recorded in the EROFS descriptor with the integrity mode, the file's size and its modification time.
   - **The file is read-only**: mode 0444, owned by micad's user, in an `images/` directory no other user may write.
   - **Before every start and restore that boots the image**, the Image Store checks the file's mode, owner, size and modification time against the record and fails the call with the reason when one differs. `image_store.rehash_on_boot: true` also measures the whole file again before each boot, at the cost of reading it.
   - **The host still never mounts or parses** the filesystem, as ADR 0008 says.
4. **What `digest-at-pull` does not do, said where the operator sees it.** No check covers a read: a block changed on disk after the check, by a disk fault or by anyone with root on the host, reaches the guest unnoticed, and root can restore a file's modification time. The configuration's description, a warning logged at every start and the host check (item 6) say so.
5. **One cache, one mode.** An image records the mode it was pulled under. An image of the other mode is refused at boot with a reason that names the mode and asks for the image to be pulled again; micad removes nothing by itself ([ADR 0034](./0034-the-node-reclaims-nothing-by-its-own-policy-and-the-runtime-api-lists-and-removes-what-it-holds.md)).
6. **The host check** (`mica host check`) reports the image cache condition as met with a warning, naming item 4, when the daemon is set to `digest-at-pull`; on the default it fails as before.
7. **On a cluster node**, the state directory is the same path inside the node agent's container as on the host (a `hostPath` of the same path), so what the host check reads is what micad uses. On the test cluster that path is `/var/mnt/mica-state`.

## Consequences

- micad starts on a Talos node with the stock kernel, at weaker integrity than ADR 0008's: a pull is still checked end to end, but the file after it is guarded by permissions and a cheap check, not by the kernel.
- An operator who wants ADR 0008's guarantee on Talos needs a kernel with `CONFIG_FS_VERITY` and an image cache that holds it; nothing here stops that.
- Measurements on the test cluster (ADR 0118 item 17, [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md)) are taken under `digest-at-pull`, and a full re-hash, if set, adds its read to every boot.

## Signs the decision was wrong

- `digest-at-pull` becomes the usual choice of organizations' clusters, so the weaker mode is what users mostly get.
- A Machine boots a changed image because the cheap check passed.

## Options considered

- **dm-verity on a loop device per image.** It would keep checking every read, but the nodes' kernel has no `CONFIG_DM_VERITY`.
- **dm-verity or fs-verity in the guest.** The guest would check what a compromised host hands it, which ADR 0008 rejected; and it would put the hash tree in the guest's image format.
- **Building a Talos kernel with fs-verity.** It changes every node of the cluster and is the operator's choice, not micad's.
- **An option that turns the check off.** Nothing would catch a corrupted pull being booted; the digest at pull costs one read per pull.

# ADR 0180: A plugin layer is a read-only file named by its digest that many Machines attach, and the runtime API applies plugins and starts with hardware, amending ADR 0009

> Status: accepted; item 6 amended by [ADR 0184](./0184-a-template-snapshot-bakes-the-plugins-that-start-services-made-when-prebaked-or-at-a-combinations-third-ask-in-a-day-within-a-disk-budget-and-a-snapshot-records-its-layers-amending-adr-0180-item-6-and-adr-0172-item-3.md)
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) has the node agent attach a plugin's EROFS layers to a running VM as read-only disks, every VM using one file (item 2), tell the Guest Agent to merge them (items 3, 4, 16), and restart a VM with hardware it lacks (items 6, 11). The node agent pulls the layers into `plugins/sha256/<hex>` under its state directory ([ADR 0179](./0179-a-nodes-plugin-cache-is-plugins-sha256-under-the-node-agents-state-directory-amending-adr-0122-item-2.md)), and reaches the VMs only through the runtime API, which had no call for any of the three (garamsh/mica#1237):

- A disk of the runtime API is a file of micad's `disks/` that a client created, with one holder ([ADR 0009](./0009-a-machines-root-disk-is-a-sparse-raw-file-with-one-holder.md), RA-62), given to its holder's user ([ADR 0038](./0038-a-disk-file-belongs-to-the-machine-that-holds-it.md)) and recorded by a snapshot ([ADR 0041](./0041-a-snapshot-records-its-disks-a-restore-takes-exactly-those-and-a-non-root-disk-reaches-the-guest-by-hot-plug.md)). A layer is none of these: many VMs read it at once and no VM may own it.
- The Guest Agent serves `ApplyPlugins` under the feature `plugins/v1` (#1123), but the daemon named only `terminal/v1` and `remove-file/v1` in its `Hello`, and the runtime API had no call that reaches it.
- Stop and Start keep a Machine's root disk, and Set resources raises a stopped Machine's memory ceiling, but nothing gives a Machine nested virtualization or a GPU.

Candidates weighed for the layer: a field `layer` on `DiskAttachment` with a client-given path (the issue's first proposal), which mixes a shared read-only file into the disk rules of holder, owner, mount path and snapshot at every site that reads them; a disk streamed into `disks/` per VM, which loses the one copy; and calls of its own that name a layer by its digest in a directory the node's configuration names, chosen here. The lead decided that the layer is named by the digest the client gives and the daemon makes no filesystem UUID, and that the hardware goes on Start Machine, not a call of its own.

## Decision

1. **A layer is named by its digest and found in the node's layer directory.** micad's configuration may name `layers.directory`, an absolute directory on the filesystem of its state directory, where a layer is the file `<directory>/<hex>` for the digest `sha256:<hex>`. With the chart it is the node agent's `plugins/sha256` (ADR 0179). The file must be a regular file reached through no link at its last component, readable by all, writable by no group or other, and an EROFS (its superblock's magic); its content must hash to the digest. The digest is checked the first time the daemon uses that file, and again only when the file's device, inode, size, modification or change time differ. A file that fails a check is precondition failed naming why, since the node's file and not the request is at fault, and a digest of no file is not found. A node with no layer directory refuses every layer call as precondition failed, naming the setting. micad opens no path a client names.
2. **Any number of Machines attach one layer, read-only, amending ADR 0009 for layers alone.** A root disk and a disk Create disk made keep one holder. A layer is never given to a Machine's user, since it is shared; its file being readable by all is what lets each VMM open it. It is not a disk: List disks does not report it and the disk calls do not take its digest.
3. **Attach layer and Detach layer** take a Machine and a digest. Attach is accepted in every state but Paused and Faulted, on a Driver with the hotplug capability, as a disk's attach is (ADR 0041): a Running Machine's VMM gets the drive and its guest finds the device, read-only, under the disk ID `layer/<digest>`, which no disk ID can be; a Created or Stopped Machine's layers are plugged at its next start after its disks. A repeat succeeds. At most 64 layers per Machine (32 plugins of two layers each), the 65th precondition failed. Detach on a Running Machine asks the guest to release the device, then removes the drive; a device whose files are open is precondition failed, as a disk's is. The Machine reports each layer's digest, size and the filesystem UUID read from its superblock.
4. **Apply plugins passes the guest's `ApplyPlugins`.** It names a Running Machine and the whole list, each plugin with its name, the digest of its usr layer and, when it has one, of its etc layer, its base and its services; the daemon gives the guest each layer's filesystem UUID from the Machine's record. A layer the Machine has not attached, and a Machine whose agent did not answer `plugins/v1` at its last start, are precondition failed, naming them; the daemon names `plugins/v1` in its `Hello`. A plugin the guest refuses for its base is precondition failed naming the plugin and the guest's reason, nothing changed.
5. **A daemon restart settles a Running Machine's layers as it settles its disks** ([ADR 0023](./0023-a-restart-settles-a-running-machines-disks-against-the-vmms-drives.md)): a layer the VMM has no drive for is dropped from the record, a hot-plugged one is found by the guest again.
6. **A snapshot of a Machine that holds a layer is refused** as precondition failed, naming the layers, until a snapshot records them (ADR 0122 item 7, garamsh/mica#1127).
7. **Start Machine takes hardware**: nested virtualization and a GPU, given only to a Created or Stopped Machine (precondition failed on a Running one), kept on the Machine for its later starts until a start names other, and refused as unsupported by a Driver that cannot give it.
8. **Release 7 of v1alpha2** carries Attach layer, Detach layer, Apply plugins and `Machine.layers`; the hardware of item 7 joins the release that builds it.

## Consequences

- The node agent attaches a plugin's layers and applies the list through the runtime API alone, and reports a plugin `RestartRequired` when the Machine's agent lacks `plugins/v1`.
- The layer directory has to be on the state directory's filesystem, since a Driver hard-links a disk's file into the VMM's run directory; a node configured otherwise fails the attach.
- Hashing a large layer at its first use costs one read of it.
- A Machine with plugins cannot sleep on the node's disk until item 6 is lifted.

## Signs the decision was wrong

- Layers come from somewhere other than one directory per node, such as a second cache, and a client needs to name where.
- A Driver cannot hot-plug 64 read-only drives, and the bound has to follow the Driver.
- The first use's hash delays an attach enough that a client times out.

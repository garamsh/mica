# ADR 0221: A claim reaches a VM as one disk image file in the claim's filesystem, attached at boot under a lock, with a generation a snapshot must match, amending ADR 0193 item 7 and ADR 0187

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A Pod's volumes are directories of its VM's root disk, a tmpfs of the guest or an image ([ADR 0193](./0193-a-pod-is-one-vm-that-runs-its-containers-each-in-a-root-of-its-own-over-its-images-read-only-disk-and-the-runtime-api-holds-a-pod-form-machines-containers-superseding-adr-0155.md) item 7), and each ends with the Pod. A workspace that changes its image is a new Pod that starts cold, so what it kept in `/workspace` is lost (garamsh/mica#833). A PersistentVolumeClaim outlives the Pod, and `mica-node` does not carry one.

Four facts bound the way in:

- The kubelet mounts a claim of volumeMode Filesystem on the node, below the Pod's directory. What a guest writes is not trusted, so the node must not mount it.
- A snapshot copies the root disk and holds the guest's memory, page cache included ([ADR 0187](./0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md)). A claim is the client's and is not copied, so the two can part.
- A disk hot-plugged into a VMM is a hard link in its run directory ([ADR 0042](./0042-the-supervisor-links-the-files-a-process-description-lists-into-the-run-directory-before-the-vmm-starts.md)), and a hard link does not cross filesystems.
- Neither the kubelet nor a storage driver detaches a volume whose filesystem any mount namespace of the node still holds.

## Decision

### The disk

1. **A Pod uses an ordinary claim**: volumeMode Filesystem, every access mode of it `ReadWriteOnce` or `ReadWriteOncePod`, and `volumeMounts` as with any runtime, `readOnly` and `subPath` included. micad keeps one disk image in the filesystem the kubelet mounted and gives it to the VM as a virtio-blk disk on both VMMs. Its ext4 is read by the guest alone. A claim that is `ReadWriteMany` or `ReadOnlyMany`, of volumeMode Block, or mounted with `persistentVolumeClaim.readOnly` is refused, naming the volume and why; so is one whose volume the kubelet mounts nothing for below the Pod's directory, which is a `hostPath` PersistentVolume. micad also refuses a directory that is not the root of a mount, since a mount that did not reach it would leave the image on the node's own disk. This gives the claim, a kind [ADR 0220](./0220-a-pod-that-mounts-a-volume-a-mica-vm-does-not-carry-does-not-start-amending-adr-0193-item-7.md) refuses, its case; every other kind is refused as before.
2. **The image is `.mica-volume/disk.img`**, beside `disk.json`, which holds the disk's identifier and generation, and `lock`. A claim's filesystem is empty when it holds nothing but an empty `lost+found` and what an unfinished creation of ours left. One that holds anything else and no `.mica-volume` is refused, and nothing of it is changed: a repair of the claim's filesystem may have moved the disk's directory to `lost+found`, and a new disk would hide it. Once `.mica-volume` is there, other entries are left alone: the kubelet itself makes the directory of a `subPath` there.
3. **The three files appear together or not at all.** micad makes them in a directory `.mica-volume.new-<random>`, writes each out, renames that directory to `.mica-volume` and writes out the filesystem's root. A rename onto a directory that is not empty fails, so of two creations one wins and neither replaces a disk. `mkfs.ext4` runs only on a file this call created, through its descriptor. No path formats a file that was there before: an image that is short, has no ext4 or lacks its record is refused.
4. **The image is sparse, and its size is the smaller of the claim's capacity and the room the filesystem has**, less a sixty-fourth and at least 16 MiB for the outer filesystem's own metadata, so the guest meets the end of its own disk (ENOSPC) before the outer filesystem meets its. The capacity counts because a volume can be a directory of a larger filesystem, as a local volume is.
5. **The image grows at a cold start** when the claim has grown, and the guest grows its ext4 before a container mounts it, asking the kernel only where the two sizes differ. A filesystem that does not grow, as the kernel grows none that is marked with errors, is mounted at its old size with a warning on the guest's console, since a Pod that does not start would hold the files back. Nothing repairs it by itself; the image is checked with the Pod stopped. It never shrinks. A running or restored VM keeps the size it has: Firecracker resizes no drive a guest has mounted. A Pod whose claim has grown since its Sandbox's suspend snapshot therefore boots cold, so growth arrives at the latest with the next Pod.
6. **What another Pod left in the claim is not trusted.** micad opens everything beneath the claim's root without leaving it, takes only regular files, and reads of the image its size and the 16 bytes of the ext4's UUID.

### In the guest

7. **The disk is attached at boot**, after the root disk in `BootSpec.Devices`, at the VMM's own path `/disk/<n>`, which is what a VMM records. The supervisor binds that one file there, so the jail sees the image and nothing else of the claim, and a restore binds the new Pod's path at the same place. The guest finds the disk by its ext4's UUID, as it finds the root disk. Two claims of one Pod that are clones of each other have one UUID and are refused.
8. **A container is given the directory `volume` of the inner ext4**, not its root, so it sees no `lost+found`.
9. **The top directory is writable for any user, mode 0777 as an `emptyDir`'s, and is made so at every cold start**, since the next image may run as another user. What lies in it keeps its owner and mode. With `fsGroup` the directory also has that group and the setgid bit, so files made in it have the group. The group is not applied to what is already there, and the mode stays 0777, because the guest is not given a container's supplementary groups today and would otherwise lock its user out.

### What is written when

10. **The guest freezes the claims' filesystems before every pause**, so while a VM is paused, asleep on the disk or suspended, the disk holds everything it was given. micad first has it write them out (`syncfs`), which takes as long as the data does, and then freeze them (`FIFREEZE`). The freeze does not say when data written between the two is lost, so the guest asks for the write-out once more over the frozen filesystem, where it has only that to answer. A write-out that fails fails the pause, and every later one of that VM, since the kernel reports lost data once and drops it, and with it the suspend, which is tried again within the bound of [ADR 0202](./0202-a-suspend-that-keeps-failing-ends-its-pod-without-its-memory-after-three-attempts-or-its-grace-period-a-suspends-take-runs-on-a-bound-of-its-own-and-a-pass-keeps-a-just-finished-suspends-snapshot-for-a-grace-amending-adr-0187-items-2-4-and-8.md). A resume and a restore thaw them. The guest also thaws them itself 10 seconds after it was asked to freeze, so a daemon that ends between the freeze and the pause does not leave a guest stuck.
    **A pause never succeeds over a thawed filesystem**: micad counts 5 seconds from before it sends the freeze to the VMM's confirmed pause, by a clock that began before the guest's did. Past them the pause has failed: micad resumes the VM, thaws it and tries again, three times in all, and then answers the failure with the VM Running.
    **The write-out ends with its caller.** `mica-node` waits 5 minutes for a pause and micad's own bound is 10, so a longer write-out would pause a VM that nobody resumes. micad ends the write-out when its caller has gone, resumes a VM it paused meanwhile, and leaves it Running. Other Pods of the node start and end while one is written out.
11. **At a normal stop the guest writes out before it powers off.** containerd stops a sandbox with SIGKILL, for which `mica-node` gave the VM no time; a VM with a claim is given `StopGrace`, 30 seconds. What is not written out by then is lost, except what a program synced. A VM killed is a power cut, and ext4's journal recovers the disk at the next mount, in the guest.
12. **A snapshot of a Machine with a claim is taken of a paused Machine only.** A suspend pauses the VM, snapshots it, names the snapshot on the Sandbox and ends the VM without letting it run again, so its containers are not sent SIGTERM: what they wrote after the snapshot would outdate it. A suspend that fails has the VM run on, and one that is given up ([ADR 0202](./0202-a-suspend-that-keeps-failing-ends-its-pod-without-its-memory-after-three-attempts-or-its-grace-period-a-suspends-take-runs-on-a-bound-of-its-own-and-a-pass-keeps-a-just-finished-suspends-snapshot-for-a-grace-amending-adr-0187-items-2-4-and-8.md)) ends it by the stop of item 11.

### One writer, one point in time

13. **The generation is a random value of 128 bits, drawn anew before a VM's vCPUs run on the disk**, at a start, at a resume and at a restore, written out before the VMM is told, **and when a snapshot is taken**, while the guest is frozen and before the snapshot records it. A snapshot records each claim's disk identifier and generation, and a restore needs both to equal what the disk has; no generation is before or after another. The first rule covers another VM that wrote, a VM that ran on after its snapshot, and a second restore of one snapshot. The second covers a backup or clone of the claim taken earlier in the same run and put back: no copy older than the freeze carries the snapshot's generation, and none comes to it however often a VM starts on it.
    **A restore loads the VM paused, renews the generation, and then resumes it**, on both VMMs. A load that fails has run nothing and changes nothing, so the snapshot can be restored again. A micad killed between the renewal and the resume makes the snapshot stale though the VM never ran: the memory is lost and the files are not, and that is accepted, since the other order could run a VM twice on one snapshot. micad records a restore with a claim before it makes the root disk and starts the VMM, so its next start ends the VMM of a restore it did not finish and removes that root disk, and the restore can be repeated under the same Machine identifier, as `mica-node`'s wake does. The disk is kept, with a warning in the log, where the snapshot it was copied from is gone, where a saved Machine names it or a record that could name it cannot be read, and where Create disk made it; the claim's disk is never touched. An unrecorded VMM is left running ([ADR 0071](./0071-a-start-reconciles-what-it-finds-and-leaves-a-supervisor-no-record-holds-running-as-an-orphan.md)) and would keep the claim locked.
14. **A refused restore boots cold.** `mica-node` restores a suspend snapshot, and when micad refuses it for a claim (`Failure.stale_volume` names it), discards the snapshot, records the Warning Event `SuspendSnapshotDiscarded` on the Pod with the reason, and boots the VM. A wake from the node's disk refused this way fails and the Pod has to be replaced: its containers cannot be started again under it.
15. **One lock is held as long as the VM can write.** micad takes `flock` on `lock` before it reads the record and hands the descriptor to the Machine's supervisor, which outlives micad and leaves it open in the VMM too: the kernel closes a killed supervisor's files before it has ended the VMM. A second VM of the node is refused. Across nodes nothing of ours stands in the way: the claim's access mode and the storage driver's attach keep it on one node, and a driver that attaches a `ReadWriteOnce` volume twice breaks it.
16. **A VM asleep on the node's disk keeps its Pod**, so the claim stays mounted and its generation stays; the wake renews it.
17. **No copy is made that could write one disk twice.** A template snapshot is neither made from nor given to a Pod with a claim, so a warm pool's Sandbox with one boots instead of waiting on the disk. A `SandboxSnapshot` of a Sandbox with a claim fails with the reason `ClaimMounted`, and a Pod with a claim is not restored from one.

### On the node

18. **The kubelet's `pods` directory is mounted into each handler's micad container at the same path, HostToContainer**, and in no other. micad closes what it opened once the supervisor has it. The supervisor's virtiofsd child made its mounts private and so kept a copy of every mount of the node, another Pod's claim included; it now makes them slaves, so an unmount reaches it.
    **Each micad container therefore sees every volume of every Pod of the node**, Secrets and service account tokens included, not claims alone. It is no more than the container could reach before: it is privileged and in the node's PID namespace, so it reads the same files through `/proc/1/root`, and whoever controls micad is root on the node. It is not narrowed, because a Pod's directory does not exist when the container starts and a mount cannot be added to it later. A VMM sees none of it: its root holds the one image (item 7).
19. **`mica-node` reads the PersistentVolumeClaim** (its volume's name, modes and capacity) with a new right to `get` it, and finds the mount below `pods/<uid>/volumes/`.
20. **The runtime API adds this as release 16**: the volume medium `CLAIM` with `host_path` and `fs_group`, `claims` on Restore Machine with each claim's new path, and `Failure.stale_volume`. The Guest Agent names the feature `claims/v1`, and a Machine with a claim is not started on an agent without it.

## Options considered

- **virtio-fs.** It needs no image and the files stay readable on the node, but Firecracker has none, so half the classes would lack it, and a snapshot does not hold its state.
- **A raw device from volumeMode Block.** The disk would be the volume, with no outer filesystem. A Pod then has to write `volumeDevices`, which has no mount path, so the mount would need an annotation of ours, and the same Pod would not run under another runtime.
- **A device-mapper target over the device below the kubelet's mount.** It saves the outer filesystem's cost, and writes below a filesystem the kernel has mounted, which corrupts both; a volume with no block device below it has none to map.
- **Hot-plug, as every other disk.** The hard link cannot be made across filesystems, and a second way into a running jail would be a new right of the supervisor.
- **A hidden marker instead of a refusal for a claim with files.** The files would vanish from the workspace with no word.
- **`syncfs` without the freeze.** Shorter by a call and its thaw, and loses what is written between it and the pause when the next Pod boots cold.
- **The image's size and modification time as its identity**, as a snapshot records a disk's (ADR 0041). A write through a restored page cache changes neither for certain, and a clone or a restored backup keeps both.
- **A counter as the generation.** It reads in order, and a backup put back and started often enough comes to the snapshot's number again, over other data.
- **`fallocate` for the whole image.** ENOSPC would be certain not to come from below, and a claim would cost its whole size at once on storage that is thin.
- **Restore under a grown claim, at the old size.** It keeps the memory, and the growth someone asked for would not arrive until some later cold start.

## Consequences

- Another runtime sees `.mica-volume` in the claim and not the files. Getting them out is a Pod of a MICA class that mounts the claim and copies, or a loop mount of the image on a machine whose owner trusts it ([persistent-volumes.md](../../operations/persistent-volumes.md)).
- Data is written through two filesystems, and each has a journal.
- A pause waits for the claim's write-out, so a VM with much unwritten data takes longer to fall asleep, and a suspend that needs more than 5 minutes fails and is tried again within the bound of item 10; a wake costs a small write to the claim.
- A backup or a clone of the claim taken while the VM runs is what a power cut leaves. One taken while it sleeps is whole.
- A Pod of another runtime on the same node can mount the same `ReadWriteOnce` claim and write to the image. The lock binds VMs alone.
- A `hostPath` PersistentVolume, the default of some local provisioners, does not work; the same provisioner's `local` volume does.
- Durability and movement between nodes are the storage class's.

## Signs the decision was wrong

- Workspaces are slowed by the second filesystem enough that people put `/workspace` back on the root disk.
- Snapshots are refused for their generation where nobody can say what wrote the disk.
- Storage whose `flock` does not hold between two processes of one node is in use.

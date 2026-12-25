# Persistent volumes

A Pod of a MICA RuntimeClass that keeps files in a PersistentVolumeClaim: what the cluster needs for it, which claims work, and how the files are kept, grown and taken out.

Checked by reading `host/internal/node/claims.go`, `daemon/internal/claimfile/` and the chart, and by the tests `e2e/claims_test.go`, which run a claim on a loop device through both VMMs with the kubelet's mounts made by the test, and `e2e/kubernetes/claims_test.go`, which run Sandboxes of `mica-light` with a claim of a `local` PersistentVolume on a k3s node. No CSI driver and no Talos node was used; what rests on reading alone says so. Why it works this way: [ADR 0221](../architecture/adr/0221-a-claim-reaches-a-vm-as-one-disk-image-file-in-the-claims-filesystem-attached-at-boot-under-a-lock-with-a-generation-a-snapshot-must-match-amending-adr-0193-item-7-and-adr-0187.md).

## What a claim needs beyond v0.2.0

| What | Which |
|---|---|
| Chart value | `node.kubelet.rootDir`, the kubelet's `--root-dir`; `/var/lib/kubelet` by default. Set it only where the kubelet has another |
| Host path | `<rootDir>/pods`, which the kubelet makes, in each handler's micad container (`mica-light`, `mica-computer`) at the same path, writable |
| Mount propagation | `HostToContainer` on that path, so the directory has to be on a shared mount of the node, as every CSI driver needs it. `mica-node` reads the same directory below `/host`, which it had |
| RBAC | the ClusterRole `mica-node` may `get` `persistentvolumeclaims`, in every namespace |
| Programs on the node | none: `mkfs.ext4` is the `mica-node` image's |
| Kernel of the node | 5.8 or later, whose `statx` says whether a directory is a mount; without it every claim is refused |
| Both containers of one release | the node agent and each micad are one image; a micad of an earlier release refuses a Pod with a claim, naming the release it needs |

- **A Talos node** needs nothing of MICA's beyond these: no extension and no machine configuration. The kubelet's root is `/var/lib/kubelet` there. What the storage's own driver needs of Talos is that driver's to say. This row was read, not run.
- **The storage** has to give a volume the kubelet mounts as a filesystem, `ReadWriteOnce` or `ReadWriteOncePod`: a CSI volume formatted ext4, for one. A volume that can be grown and moved between nodes gives the workspace the same.

## Which claims work

| Claim | In the VM |
|---|---|
| volumeMode `Filesystem`, `ReadWriteOnce` or `ReadWriteOncePod`, of a CSI driver or a `local` PersistentVolume | yes |
| `ReadWriteMany` or `ReadOnlyMany`, among other modes too | refused |
| volumeMode `Block`, or `volumeDevices` in the Pod | refused |
| `persistentVolumeClaim.readOnly: true` in the Pod's volume | refused: set `readOnly` on the `volumeMounts` |
| A `hostPath` PersistentVolume, which some local provisioners make | refused: the kubelet mounts nothing for it. Have the provisioner make `local` volumes |
| One that already holds files of another runtime | refused, and nothing of it is changed. Use an empty claim; an empty `lost+found` alone is empty |
| One without `.mica-volume` whose `lost+found` holds something | refused: a repair of the claim's filesystem may have moved the disk there. Move its directory back to `.mica-volume` at the claim's top, or empty `lost+found` |

A refused Pod does not start, and its events name the volume and why. `readOnly` and `subPath` of a `volumeMounts` entry work. No `claim` figure counts into the VM's root disk, whose size is still the containers' ephemeral storage or `node.machineDefaults.rootDisk`.

## Who may write

The directory a container is given is mode 0777, as an `emptyDir`'s, at every start of a VM without its memory, so the next image may run as another user. Files in it keep their owner and mode: a file only uid 1000 may read stays so for an image of uid 2000. With `fsGroup` in the Pod's `securityContext` the directory also has that group and new files take it; files already there keep theirs.

## Size and growth

- The disk in the claim is a sixty-fourth and at least 16 MiB smaller than the claim, room its own filesystem needs. A container that fills it gets `ENOSPC`, and nothing on the node fills up.
- **A claim that has grown is larger for the next Pod**, not for the running one: raise the claim's request, wait for `status.capacity`, and end the Pod. A Suspended Sandbox whose claim has grown boots cold, with its files and without its memory.
- A claim never shrinks.

## Suspend, sleep and a changed image

| What happens | Memory | Files in the claim |
|---|---|---|
| Suspended, then Running with the same images and Pod template | kept | kept, of the same moment |
| Suspended, then given other CPU or memory limits, command, arguments, working directory, environment, security context, volume mounts, volumes, `shareProcessNamespace` or init container `restartPolicy` | lost: `mica-controller` releases it while no Pod is scheduled, with the Warning Event `SuspendSnapshotDiscarded` on the Sandbox; where a Pod reaches the node first, the Event is on the Pod and names what differs | kept, with what the programs had written and not yet synced |
| Suspended, then given another image | lost, as for the change above | kept, with what the programs had written and not yet synced |
| Suspended, then Running after the annotation `sandbox.garam.sh/suspend-snapshot` was taken off | lost | kept, with what the programs had written and not yet synced |
| Asleep in memory or on the node's disk, then woken | kept | kept |
| Another Pod wrote to the claim, or a backup of it was put back, after the suspend | lost: the Pod's Warning Event `SuspendSnapshotDiscarded` says so | what the claim holds |
| The Pod deleted | lost | what was synced is kept, and so is the rest when the VM writes it out within 30 seconds |
| The node or the VM lost its power | lost | as after a power cut: what was synced is there |

- A changed Sandbox that `mica-controller` releases loses the annotation `sandbox.garam.sh/suspend-snapshot` and the pin to its node, and gets `sandbox.garam.sh/suspend-released`: changing the Pod template back does not bring the memory back. An annotation written by v0.3.2 or earlier is left as it is.
- What the Pod declares is what is compared: a changed Secret or ConfigMap behind `valueFrom` or `envFrom` is not seen, and the programs of the restored VM keep the old value.
- A Suspended Pod with a claim ends with its VM paused, so its programs get no SIGTERM: they go on in the next Pod.
- A `SandboxSnapshot` of a Sandbox with a claim fails with the reason `ClaimMounted`, and a Pod with one starts from no template snapshot, a warm pool's included, which boots instead.
- A suspend writes the claim out first. One that takes longer than 5 minutes fails and is tried again; after three failures, or once the Pod's grace period has passed, the Pod ends without its memory, within the 30 seconds of a deletion. A suspend refused for want of memory to write it is such a failure: the refusal leaves the VM running at the micad API; on Kubernetes the Pod then ends within ADR 0202's bound, without its memory, with a `SuspendMemoryNotKept` event that carries the reason.
- A node agent killed in the middle of a restore can cost the memory, never the files: the next Pod boots cold.
- **One VM writes at a time.** The node refuses a second VM on the same claim. Between nodes it is the claim's access mode and the storage driver that keep the volume on one node, and nothing of MICA's does. A Pod of another runtime on the same node can mount the same `ReadWriteOnce` claim: do not let one.
- Keeping copies of the data and moving the volume to another node are the storage class's. A backup taken while the VM sleeps or is Suspended is whole; one taken while it runs is what a power cut leaves.

## A disk marked with errors

ext4 marks a filesystem in which its kernel found an error. The VM still mounts such a disk, with its files, and does not grow it. The only word of it is a line on the VM's console, which begins `guest-agent: warning: the filesystem of claim volume`; no Event is recorded. Nothing repairs it by itself. To repair it, end every Pod on the claim, mount the claim on a machine you trust with its content, take a copy, and check the image:

```sh
e2fsck -f <claim>/.mica-volume/disk.img
```

The next Pod grows the disk again. A Sandbox that was Suspended before the repair has to boot cold: take the annotation `sandbox.garam.sh/suspend-snapshot` off it before it runs, since its memory is of the disk as it was.

## Getting the files out

Another runtime that mounts the claim sees the directory `.mica-volume` and not the files, which are in the ext4 of `.mica-volume/disk.img`. Two ways:

1. **A Pod of a MICA class** that mounts the claim, once the workspace's Pod has ended, copies them, as `kubectl cp` or `tar` through `kubectl exec` do.
2. **On a machine you trust with the content**, since its kernel then reads a filesystem a guest wrote: with no Pod on the claim, mount the claim there and then its image, read-only. The files are in the directory `volume`.

```sh
mount -o loop,ro,noload <claim>/.mica-volume/disk.img /mnt
ls /mnt/volume
```

`noload` leaves the journal alone, so mount the image of a VM that was killed without it, on a copy.

Do not change, rename or delete anything in `.mica-volume`: a disk that is not whole is refused and never made anew over.

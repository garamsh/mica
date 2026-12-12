# ADR 0108: A Machine on a single host has one host directory attached, through a virtiofsd of its own that sees only that directory

> Status: accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mvmd#1037, which carries out garamsh/garam#2481 (comment 7654545498), items 2, 5 and 6: a personal bot shares its owner's workspace, which the owner opens in an editor on the PC. It adds to Create Machine in [ADR 0062](./0062-a-machine-created-with-restart-on-boot-that-was-running-when-its-host-went-down-is-started-again-at-the-first-arming-in-the-new-boot.md)'s list of fields, to the VMM's confinement in [ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md), and to the Machine API's spec ([naru ADR 0146](../naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md), spec release 9).

## Context

- **What a Machine can reach today.** Its own disks and its network. A bot of a person on garam's desktop keeps its workspace on the PC, where the person's editor opens it, so the Machine needs one directory of the host and nothing else of it.
- **The VMMs.** Cloud Hypervisor serves virtio-fs devices through a vhost-user back end over a Unix socket; Firecracker has no virtio-fs device. The back end is `virtiofsd` (1.15.0 reads `--shared-dir`, `--socket-path` and `--fd`, `--sandbox namespace|chroot`, `--translate-uid` and `--translate-gid` with the type `squash-guest`, and `--readonly`; read from `virtiofsd --help` on the PC). In its namespace sandbox it enters a mount namespace whose root is the shared directory, so a path outside it does not exist for it; it opens each name below the directory without following a link, and refuses `..`.
- **A VMM is confined by the supervisor** (ADR 0015) as a user of the Machine's own that owns nothing of the host but its run directory and the files it is given. The run directory is the one place the VMM and the supervisor meet by path (ADR 0019).
- **The guest** mounts disks at the boot step `mount the disks` and the path rules of the file API apply to each mount path ([guest.md](../guest.md)).
- **Who is the owner.** A directory on the PC belongs to the person who works in it. Files the bot writes must be that person's to edit, and never root's, whatever user the entrypoint runs as in the guest.

## Decision

**A Machine may be created with one host directory, which a `virtiofsd` started for that Machine alone shares with the guest at a mount path; the node allows only directories under a root its configuration names, checked after resolving every link; a guest write lands as the directory's owner.**

1. **The field.** Create Machine takes an optional `host_directory` with a `path`, an absolute path on the host, and a `mount_path`, where the guest mounts it, which obeys the rules of a disk's mount path. The Machine reports it, with the `path` as the node resolved it and the `uid` and `gid` of its owner. It is fixed for the Machine's life; both forms of Machine accept it except an OS-form Machine, which has no guest agent to mount it. The runtime API stays `v1alpha2`: the field is optional.
2. **Which directories.** The node's configuration has a section `host_directory` with a `root` and the path of `virtiofsd`. Without it a create naming a host directory is refused as `PRECONDITION_FAILED`, since the node allows none. With it, mvmd resolves the `path` with every link followed, and refuses it, as invalid, unless the result is a directory strictly below the root as the root itself resolves, and not the root, `/`, or any directory a Machine's own state holds (mvmd's state directory and the run, disk and snapshot directories below it). A path that is not absolute and clean, one with a `..` element, and a directory whose owner is root (uid 0) are refused too: a root-owned share would let a guest write as root. The check is made at Create and again at every Start, on the path as it is then, so a link put in place of a component between the two is checked again and a directory moved out of the root is refused with the Machine's start.
3. **One directory, one Machine.** A directory, as resolved, that another Machine holds, or that lies inside or contains the directory another Machine holds, is `CONFLICT` naming the Machine. There is no switch to share one directory between Machines in this release: the caller who needs it asks for one by a later ADR, which would add the field without changing this rule for the Machines that do not use it.
4. **A virtiofsd for each Machine.** The supervisor starts it as a child of its PID namespace before the VMM, with `--sandbox namespace`, the resolved directory as `--shared-dir`, a listening socket it made in the Machine's run directory, given to the VMM's user alone and passed as a descriptor with `--fd`, and `--translate-uid squash-guest:0:<uid>:4294967295` and the same for the gid with the owner's ids, so that every uid a guest process has is the owner on the host. It ends the namespace, and so the Machine's VMM, when virtiofsd ends, as it does when the VMM ends. virtiofsd is the host's own package, never pinned by digest; its path comes from the configuration. It is not in the VMM's root, and the VMM holds the socket and nothing more: no path of the host.
5. **The Driver.** Cloud Hypervisor takes the device as `--fs tag=host,socket=/run/virtiofsd.sock` and its memory as shared (`--memory shared=on`), which virtio-fs requires. A Driver that cannot serve it, Firecracker, reports no `host-directory` capability, and a create with the field on a node whose Driver lacks it is `PRECONDITION_FAILED`. A Machine with a host directory is not snapshotted and cannot be restored from a snapshot, since virtiofsd keeps the guest's open files and cannot be started again into a restored guest: Snapshot is `PRECONDITION_FAILED` for it.
6. **The guest.** The `Boot` call carries the tag and the mount path, and the agent mounts `virtiofs` there, read-write, with `nodev` and `nosuid`, in the booted root at the step `mount the disks`, resolving the path as a disk's mount path is resolved, before the entrypoint starts. A mount that fails fails the boot at that step. The guest kernel needs `CONFIG_FUSE_FS` and `CONFIG_VIRTIO_FS` built in.
7. **Single host only.** The Machine API's spec takes `hostDirectory` (`path`, `mountPath`) in spec release 9. `naru-hostd` accepts it in single-host mode alone and passes it to mvmd; orch answers 422 `invalid` naming `spec.hostDirectory`, so does a hostd that is under an orch, and so does a single-host hostd whose mvmd allows none. `mvmctl setup single-host --host-directory-root DIR` has the host's mvmd allow DIR and no other root.

## Options considered

- **A bind mount into the guest's disk image, or a 9p share.** A bind needs no device but gives the guest no write path, and 9p's server is in the VMM's own process, which the confinement keeps from the host. virtio-fs has a server outside the VMM that can be confined by what it sees.
- **Run virtiofsd as the owner, without a translation.** It maps the owner to root in a user namespace only with subordinate ids the PC may not have, and every guest uid but root becomes a different host uid. The translation needs neither.
- **Check the root and the links once, at Create.** A directory renamed or replaced by a link afterwards would be shared. The check is made again where the share is made.
- **Let the VMM's user hold the directory.** The VMM would own a path of the host. The server sees it and the VMM sees a socket.

## Consequences

- A Machine on a node with the Firecracker Driver cannot have a host directory, and garam's desktop runs the Cloud Hypervisor Driver. A host that runs one needs the distribution's `virtiofsd` package, and the guest kernel needs the two options.
- A guest user may create a link in the share that points anywhere; it is read by the guest's own kernel and never followed by the server, so it reaches nothing of the host.
- A file the guest writes is the owner's on the host, mode as the guest gave it, so a guest process can make a file the person cannot read by its mode; that is the person's to change.
- A Machine with a host directory has no snapshot until a later decision gives it one.
- Verifying a read of a host file outside the directory through `..` and links needs a real VMM, and is listed in the pull request for the PC.

## Signs the decision was wrong

- A guest reaches a host path outside the directory by any means; the first report is a defect of the share, not of the guest.
- Callers ask to share one directory between Machines more than rarely, or to keep a snapshot of a Machine that has one.
- The translation shows files to the guest with an owner that confuses tools there, so that the mapping should show the entrypoint's user instead.
- Owners ask for a directory outside the one root of a host, so that the root should be a list.

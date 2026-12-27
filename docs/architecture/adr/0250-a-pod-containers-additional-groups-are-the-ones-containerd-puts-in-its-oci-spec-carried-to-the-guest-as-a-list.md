# ADR 0250: A Pod container's additional groups are the ones containerd puts in its OCI spec, carried to the guest as a list

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A container's process runs as a numeric `uid:gid`, the one containerd resolved. The guest gives a numeric user no supplementary groups, so a Pod's `supplementalGroups` and `fsGroup` and the image's `/etc/group` entries of its user do not reach the process.
- containerd's CRI plugin computes `process.user.additionalGids` of each container's OCI spec from the image's `/etc/group` and the Pod's security context, `supplementalGroupsPolicy` included, and runc gives a process exactly those.

## Decision

1. **The node agent passes `process.user.additionalGids` as it is**, on Create container and on each Exec, as `additional_gids` of the runtime API (release 25).
2. **Neither `micad` nor the Guest Agent adds or removes a group of that list.** The guest gives the process those groups, beside the ones its user's name brings for a user given by name, which a Pod's container never is.
3. **A list is bounded as the kernel bounds it**, 65536 entries, and 4294967295, which names no group, is invalid. Root's group, 0, is an id like any other: whether a Pod may have it is for Kubernetes' admission to say.
4. **An Exec with no user and no additional groups has the container's both.**

## Consequences

- A Pod's container has the groups the same Pod has under runc, and a change of how containerd computes them reaches MICA with no change to it.
- A node or a guest from before the field drops it, and the process has no additional group, as before.

## Signs the decision was wrong

- `id -G` in a Pod's container differs from the same Pod's under runc.

## Options considered

- **Compute the groups in the guest from the Pod's security context.** It would repeat containerd's rules, `supplementalGroupsPolicy` among them, and drift from them.
- **Send the user by name, for the guest to look up.** The image's groups would come, and the Pod's `supplementalGroups` and `fsGroup` would still be missing.
- **A release gate that refuses a node of an earlier release.** A node of an earlier release runs the container as it did before the field existed.

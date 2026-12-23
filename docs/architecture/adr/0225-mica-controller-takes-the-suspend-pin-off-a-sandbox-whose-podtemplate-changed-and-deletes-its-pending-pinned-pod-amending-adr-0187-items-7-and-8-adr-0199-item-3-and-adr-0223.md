# ADR 0225: mica-controller takes the suspend pin off a Sandbox whose podTemplate changed, and deletes its Pending pinned Pod, amending ADR 0187 items 7 and 8, ADR 0199 item 3 and ADR 0223

> Status: accepted
> Date: 2026-12-23

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A Suspended Sandbox is pinned to the node that holds its memory by required node affinity ([ADR 0187](0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md) item 3). One given other limits, programs or volumes will not have that memory restored ([ADR 0223](0223-a-suspend-snapshot-of-a-pod-that-declared-other-limits-programs-or-volumes-is-discarded-and-a-sandboxsnapshot-of-other-limits-refused-amending-adr-0187-item-6-adr-0199-item-1-and-adr-0169-items-1-and-5.md)), but only a Pod that reaches the node finds that out. When the node has no room, or is down, the Pod stays Pending for good (issue #1408). A caller often changes the podTemplate and sets `Running` in one patch, and the Sandbox controller then makes the Pod at once.

## Decision

1. **`mica-controller` releases the Sandbox, not the node agent.** The pinned node's agent is the one that cannot act when its node is down.
2. **The suspend annotation carries a digest of the podTemplate its VM was made from**, `templateDigest`: the node agent takes it from the Sandbox as it makes the VM and keeps it with the Pod's declaration. It covers what ADR 0223 item 1 lists, each limit by its size, each container's image and the runtime class. It holds no value of the environment, only digests, and begins with its version. An empty list or map counts as an absent one, since a typed client writes a Sandbox back without the empty ones. A podTemplate is compared with itself at another time and never with a Pod, whose spec the API server has filled in.
3. **A Sandbox is released when its annotation's digest, of a version the controller knows, differs from its podTemplate's, and no Pod of it is scheduled.** One patch, against the version read, removes the annotation, takes the pin's requirement off every term, puts back what the pin had replaced and sets the annotation `sandbox.garam.sh/suspend-released` (JSON `node`, `snapshotId`). The Sandbox gets a Warning event `SuspendSnapshotDiscarded`.

   Where the pin replaced a requirement of the Sandbox's own on a node's name, the annotation also carries `termsBeforePin`, the required terms as they were. A pinned term gets those requirements back from the term of the same match expressions, in order where as many terms have them as had them. Where that does not say which term it was, one removed or its expressions edited, it gets the requirements of every term it may have been: they can allow fewer nodes than the Sandbox's own did, or none, and never a node it forbade.
4. **A Pod of a released Sandbox that is not scheduled and requires the pin is deleted**, on its uid and resource version, so that the Sandbox controller makes it again without the pin. A scheduled Pod is never deleted: its node decides what to restore, as before.
5. **A released Sandbox is not restored from its SandboxSnapshot**, which is older than what was discarded: while `suspend-released` is there and no suspend snapshot is named, the node agent boots its Pods cold and the webhook pins none to the SandboxSnapshot's node. The node agent takes the annotation off once a later suspend's memory is restored.
6. **The node that holds the snapshot reclaims it** by its pass (ADR 0187 item 8), the annotation no longer naming it. It takes the pin off by the same function, with the terms it recorded, so after a release it finds nothing to do and adds no requirement twice. A node that holds no record of the snapshot an annotation names takes the pin off from the annotation as it discards it, so that a later suspend does not record the pin as the Sandbox's own.
7. **What only the node can compare stays with the node**: resolved values and the claim's disk. An annotation without a digest, written by v0.3.2 or before, is left as it is.

## What this amends

- ADR 0187 items 7 and 8 and ADR 0199 item 3: `mica-controller` too removes the annotation and the pin, in the case of item 3. The ClusterRole `mica-controller` gains `watch` and `patch` on `sandboxes`, and `get`, `list`, `watch` and `delete` on `pods`. The chart's ValidatingAdmissionPolicy `mica-controller-pod-delete` lets that ServiceAccount delete only a Pod with no `spec.nodeName` whose controller is a Sandbox, and matches nobody else's deletes.
- ADR 0187 item 7: terms changed since the pin get back what it replaced, rather than only losing their requirement on the node's name.
- ADR 0223 item 2: such a Sandbox's snapshot is discarded before a Pod reaches a node.
- ADR 0223 Consequences, a suspend cut off before it named its snapshot: the pass that discards it, or a Pod made before that pass, now has the next Pod boot cold (issue #1405).

## Consequences

- A changed Suspended Sandbox is scheduled wherever its volumes allow. Its memory is gone once it is released: changing the podTemplate back does not bring it back.
- A podTemplate changed between the making of a Pod and the making of its VM gives the VM's digest the new podTemplate, so that change releases nothing. The node still compares the declarations.
- A pin is left where neither a record nor the annotation says what it replaced: the node's record lost and an annotation with no `templateDigest` and no `termsBeforePin`, written by v0.3.2 or before, or for a VM whose record holds no declaration. A Sandbox may require that node of its own, and dropping that would be worse. A later suspend records the pin as the Sandbox's own, and a release then puts it back: whoever owns the Sandbox removes it.
- `mica-controller`'s token may patch any Sandbox of the cluster, so whoever holds it can rewrite any `podTemplate`, and with it what the next Pod runs. No policy narrows this: one that allows only the two annotations and the required node affinity to change has to compare a Sandbox field by field at each level above them.
- It holds every Sandbox in its cache, and the metadata of the Pods labelled `agents.x-k8s.io/sandbox-name-hash`, the label agent-sandbox gives a Sandbox's Pod. A release of agent-sandbox that renames it would leave a released Sandbox's Pending Pod undeleted until the Sandbox next changes.
- Without `mica-controller` running, a changed Sandbox stays pinned until it runs again.

## Signs the decision was wrong

- `SuspendSnapshotDiscarded` events on Sandboxes whose podTemplate nobody changed, as after an upgrade whose libraries encode a podTemplate otherwise, or a mutating webhook that rewrites Sandboxes.
- Sandboxes still Pending on a pin after their podTemplate changed.

## Options considered

- **The node agent releases.** Rejected: nothing acts while its node is down.
- **Refuse or rewrite the change in an admission webhook.** Rejected: it puts `mica-controller` in the path of every Sandbox write and cannot delete a Pod already made.
- **Compare the Pending Pod with the node's declaration.** Rejected: the API server and webhooks fill the Pod in, and a Sandbox with no Pod would wait for one.
- **Add the pin beside a term's own requirement on the node's name**, so that taking it off is its exact inverse and nothing need be carried. Rejected: affinity changed while the Sandbox runs would be ANDed with the pin, which can leave the Pod that should restore its memory Pending.
- **Remove the pin from the Pending Pod.** Rejected: the API server does not let a Pod's required node affinity change.

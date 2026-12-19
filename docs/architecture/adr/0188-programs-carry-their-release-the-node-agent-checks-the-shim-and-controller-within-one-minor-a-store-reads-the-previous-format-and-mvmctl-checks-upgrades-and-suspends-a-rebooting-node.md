# ADR 0188: Programs carry their release, the node agent checks the shim and the controller within one minor, a snapshot store reads the previous format, and mvmctl checks upgrades and suspends a rebooting node

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 6 sets the upgrade rules. Every part of a release carries the release's version. A node agent and shim of the previous minor work with the current controller and chart, so nodes upgrade one at a time. A snapshot names its format version in its `artifactType`, and a release restores the previous minor's snapshots. `mvmctl cluster upgrade-check` verifies the order before the upgrade starts: CRDs, then the controller and webhook, then the gateway, then each node's agent and shim. A node whose upgrade reboots it has its workspaces taken to `Suspended` first and restored on that node. garamsh/mvmd#1117 builds these rules.

Before this, no program carried its release. The node agent answered a fixed `dev` as its version in the shim API's `Info`, and nothing branched on it. The shim checked only the shim API version (`v1alpha1`, [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) item 7). The node agent does not call `mvm-controller`, and neither does the controller call it; both reach only the API server. The snapshot store has named its format in its artifact type since it stored OCI artifacts (`application/vnd.garam.mvmd.snapshot.v1`), but it read only that one type. The chart's labels carried no release. A `Suspended` Sandbox's VM is kept on its node and restored there ([ADR 0187](./0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md)).

## Decision

1. **A release build stamps its tag into every program.** The module `lib/release` holds the tag, set at link time with `-X github.com/garamsh/mvmd/lib/release.version=<tag>` by `make packages`, `make bundle` and `packaging/bundle/images.sh`. A build from a checkout is not stamped. Its release is empty, and any window with an unstamped side is not checked, so development and the tests run without a release.
2. **Two windows.** A node agent or shim works with a controller of its own release or of the next minor, and with nothing further (`release.Behind`). A program ahead of the controller is outside too, since the controller is upgraded first. The node agent and the shim of one node may be at most one minor apart, either one first (`release.Beside`), as each is within the same controller's window. Majors never mix. The check compares major and minor only.
3. **The shim and the node agent check each other at `Info`.** `InfoRequest` carries the shim's release and `InfoResponse` the node agent's. These are fields added to `v1alpha1`, which keeps the version under SA-1. The node agent answers a shim outside its window `FAILED_PRECONDITION`, and the shim's dial refuses a node agent outside its window, each naming both releases.
4. **The controller writes its release where every node agent reads it.** At start, `mvm-controller` merge-patches the annotation `mvmd.garam.sh/controller-release` onto each RuntimeClass of `--runtime-classes`. An unstamped controller removes the annotation instead. The node agent reads the annotation from the RuntimeClasses of its handlers at start and every 5 minutes. The chart grants the controller `patch` on RuntimeClasses and the node agent `get`.
5. **Outside the window, the node agent refuses new work and keeps the VMs it holds.** While the controller is outside the window, the shim API's `Create` is refused with `FAILED_PRECONDITION`, naming both releases. The VMs it holds, running or asleep, are not stopped. The node agent writes the Node condition `mvmd.garam.sh/ReleaseWindow`. The condition is `True` with reason `WithinWindow`, or `False` with reason `ControllerOutsideWindow` or `ShimOutsideWindow`, or `Unknown` with reason `NotChecked` while a release is not known. Its message names the three releases.
6. **The chart labels every object with its release.** Each object carries `app.kubernetes.io/version` set to the chart's `appVersion`, including the Pod templates of the node agent, the controller and the gateway. A selector does not use the label.
7. **A snapshot store reads the formats of its own release and of the release before it.** The store writes its artifact type (`…snapshot.v1`, record version 2) and reads the artifact types in a table: the one it writes, plus any the previous minor wrote. A change of format names a new artifact type and keeps the old one in the table for one minor. A field added to the record stays optional, as before. A snapshot of a type outside the table is refused, naming the types the store reads. A fixture snapshot written in a release's format is kept under the store's `testdata`, named by that release, and each later release restores it until the window passes it. The first fixture is `v0.1.0-dev.6`'s.
8. **`mvmctl cluster upgrade-check --to <tag>`** reads the cluster through the operator's kubeconfig and verifies the order before anything is replaced. It reads:
   - mvmd's CRDs, by their release label;
   - the controller, by the RuntimeClasses' annotation;
   - the gateway, by its workload's label;
   - each node's agent, by its Pod's label, and its shim, by the Node's window condition.

   It prints the steps in order: CRDs, then the controller and webhook, then the gateway, then each node, with each step's present release. It refuses, exiting non-zero, in these cases:
   - a later step is of a newer release than an earlier one;
   - a node agent is more than one minor behind the target, which would fall out of the controller's window;
   - a node's window condition is `False`;
   - a release cannot be read;
   - the target is older than the CRDs. A rollback within the window is the previous chart, and this command does not check it.

   A node whose OS is Talos is marked as rebooting, and its step says to suspend it first (item 9).
9. **`mvmctl cluster suspend-node <node>` before a reboot, `resume-node <node>` after.** `suspend-node` does the following:
   - It cordons the node, and records that it did on the Node as `mvmd.garam.sh/cordoned-for-reboot`.
   - It finds each running Sandbox whose Pod of an mvmd RuntimeClass runs there.
   - It marks each Sandbox `mvmd.garam.sh/suspended-for-node: <node>` and sets it `Suspended`, so ADR 0187 keeps its VM on the node.
   - It waits until each such Pod is gone and its Sandbox carries `mvmd.garam.sh/suspend-snapshot`. It reports a Sandbox that did not get there in time, with its last `SuspendSnapshotFailed` event, and exits non-zero. Run again, it waits again for every Sandbox it marked for the node, whatever its mode, so a retry never passes a Sandbox whose VM was not kept.

   `resume-node` sets every Sandbox marked for the node back to `Running`, removes the mark, and uncordons the node only if `suspend-node` cordoned it. The pin of ADR 0187 brings each Pod back to the node, where its VM is restored from the node's disk. Neither command reboots or upgrades anything: the operator's own tool does, between them.

## Consequences

- An upgrade that skips a minor on a node is refused at `Info`, or at `Create`, rather than failing later. The node's condition says why, and its running VMs keep running.
- A program built from a checkout and run against a release is not checked. This is the price of letting development run without stamping.
- A cluster installed before this ADR carries no release labels or annotation, so `upgrade-check` refuses it as not readable until the chart that writes them is installed.
- The controller rewrites a RuntimeClass annotation at each start. A chart upgrade keeps the annotation, since Helm leaves fields it does not render.
- A Talos node's workspaces are `Suspended` across its reboot. Their callers see `Suspended` Sandboxes, and the ones that were running come back pinned to that node.

## Signs the decision was wrong

- Operators run releases two minors apart on purpose, and ask for a wider window.
- The RuntimeClass annotation is removed or overwritten by the operator's tooling often enough that nodes report `NotChecked`.
- `suspend-node` times out on Sandboxes whose snapshots take longer than its default, often enough that its waiting needs another shape.

## Options considered

- **The node agent reads the controller's Deployment.** That needs RBAC on Deployments in the chart's namespace, and it reads what was applied, not what runs. The annotation is written by the running controller itself.
- **The controller taints Nodes whose node agent is outside the window.** That would make the controller patch Nodes and act on scheduling. The node agent's own refusal at `Create`, with its condition, needs no write outside the node's status.
- **Read the release from Go's build information.** Builds use `-trimpath -buildvcs=false`, and the main module's version is `(devel)`, so it does not carry the tag.
- **Restore any older format.** The window is one minor in ADR 0120. Keeping each reader forever would grow the store without bound.
- **Suspend every Sandbox of a node from the node agent when it sees the node cordoned.** A cordon is not a reboot: an operator cordons for many reasons, and suspending on every cordon would take workspaces down unasked.

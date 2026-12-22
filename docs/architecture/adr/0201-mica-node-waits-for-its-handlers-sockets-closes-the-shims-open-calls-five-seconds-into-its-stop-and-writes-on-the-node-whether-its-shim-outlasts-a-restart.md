# ADR 0201: mica-node waits for its handlers' sockets, closes the shim's open calls five seconds into its stop, and writes on the Node whether its shim outlasts a restart

> Status: proposed
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A rollout of the `mica-node` DaemonSet replaces the Pod that holds the node agent and both handlers' micad. The VMs are meant to outlive it ([ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2). Their supervisors and VMMs run in the cgroup of their own Pod's container, not in the DaemonSet Pod's, each supervisor in a PID namespace and process group of its own, and a restarted micad reattaches to them ([ADR 0003](./0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md)).

On garam-dev (v0.1.0-dev.17), deleting the `mica-node` Pod on bot-3 at 23:08:24Z still ended the VM of `leo-pc-check/leo-mc`. bot-3's containerd log and processes show why:

- The node's shim was of v0.1.0-dev.9. It ships as a Talos system extension, which a rollout of the chart does not change, so the node ran a shim from before [ADR 0197](./0197-the-shims-wait-asks-the-node-agent-again-while-it-cannot-be-reached-so-a-node-agent-restart-is-not-taken-for-the-exit-of-every-process-amending-adr-0154-item-3.md).
- `mica-node` did not end at its SIGTERM. Its shim server's graceful stop waited for the shim's `Wait` calls, which a running process never answers, until the kubelet killed it at the end of the 30-second grace (23:08:54Z).
- The old shim then answered each `Wait` as failed. containerd took both sandboxes and their containers for exited, with status 255, and queued a delete with a kill. The delete failed until the new `mica-node` served the shim API (23:09:11Z), and the kill retried at 23:09:30Z stopped the Machine. The new `mica-node` logged no Machine ending on its own, as it does when a VMM has died.
- The new `mica-node`'s first two starts exited, `dial /run/mica/mica-computer/micad.sock: no such file or directory`: it starts beside the micad, which serve their socket only once their Machines are restored.

Nothing on the node said its shim would end its VMs at the next rollout.

## Decision

1. **The node agent waits for each handler's runtime socket.** At start it dials each handler's socket again every second until it is served or the node agent is stopped, and logs the wait once.
2. **The node agent's stop closes the shim's open calls after five seconds.** The shim API server stops gracefully, and is stopped outright once 5 seconds have passed. A shim of ADR 0197 asks its `Wait` again until the node agent is back.
3. **The node agent writes on the Node whether its shim outlasts a restart.** The condition `mica.garam.sh/ShimCurrent` is:
   - `False`, reason `ShimEndsVMsAtRestart`, while the shim's release is before v0.1.0-dev.15, the first that carries ADR 0197, with a message naming the release and the upgrade;
   - `True`, reason `ShimOutlastsRestart`, from v0.1.0-dev.15;
   - `Unknown`, reason `NotChecked`, while no shim has stated a stamped release.

   When it turns `False`, the node agent logs a warning and records a Warning Event with the same reason and message on the Node. The condition is written at each release-window pass and when a shim's `Info` states a release.
4. **The shim's release is kept in the node agent's records.** The release the last shim stated at `Info` is in the state file (`shimRelease`), so a restarted node agent still knows the release of the shim of the Pods it holds, which do not call `Info` again.
5. **No container is refused for its shim's release.** The condition and the Event report it; a node of an old shim keeps starting Pods.

## Consequences

- A rollout no longer fails the node agent's first starts, nor holds its stop for the Pod's whole termination grace. The shim's outage shortens to the node agent's own restart.
- On a node whose shim is before v0.1.0-dev.15, a rollout still ends the VMs, as before; the Node's condition and Event now say so before the rollout. Upgrading the shim's system extension on the node is what prevents it.
- The release window (ADR 0188) is checked as before. A shim release kept from before a restart counts for it too, so a kept release outside the window shows the window as `ShimOutsideWindow` until a shim of another release calls `Info`.

## Signs the decision was wrong

- A rollout ends VMs on a node whose `mica.garam.sh/ShimCurrent` is `True`.
- A node agent waits for a handler's socket that never comes, and the Pod looks Running while no shim call is served.

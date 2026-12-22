# ADR 0197: The shim's Wait asks the node agent again while it cannot be reached, so a node agent restart is not taken for the exit of every process, amending ADR 0154 item 3

> Status: proposed
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A restart of `mica-node` keeps the VMs it runs: the handlers' micad keep them, and the node agent adopts them again from its records ([ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2). [ADR 0154](./0154-the-shim-is-built-on-containerds-shim-library-of-the-2-2-line-so-it-starts-under-every-containerd-2-raises-the-task-events-itself-and-ships-to-talos-as-a-system-extension-image-make-packages-builds.md) item 3 has the shim's own watch of a started process ask the node agent's `Wait` again while the node agent cannot be reached. The Task API's `Wait`, which containerd calls, forwarded one request and answered its failure.

containerd 2.2 calls that `Wait` for each sandbox and container it starts and holds it open for the process's life. It takes a failed `Wait` for the exit, with status 255, and deletes the task with a kill (`waitSandboxExit` and `handleSandboxTaskExit` in its `internal/cri/server/podsandbox`, the container's exit monitor in `internal/cri/server`). On garam-dev (v0.1.0-dev.12) each stop of `mica-node` ended every open `Wait` with `UNAVAILABLE` (its graceful stop's GOAWAY, then the end of the process), and containerd's log on bot-1 records "failed to get task exit status" and "received sandbox exit event ... exit_status:255" for each sandbox at 21:27:46Z and 21:39:38Z. Its deletes failed while `mica-node` was away and were retried once it was back, in an order that left each sandbox Ready while its container was taken for exited. The kubelet then restarted the container into a sandbox whose VM no longer ran, and the start failed with "the VM of sandbox ... is not running" and backed off until containerd at last recorded the sandbox's exit.

## Decision

1. **The Task API's `Wait` answers only the node agent's answer.** While the node agent cannot be reached (`UNAVAILABLE`, as during its restart), the shim asks it again every second, until it answers, the caller ends the call, or the shim shuts down. Every other answer, `NOT_FOUND` among them, is passed on as before.

## What this amends

- ADR 0154 item 3's asking again while the node agent cannot be reached now covers the Task API's `Wait` too, not only the shim's own watch for `/tasks/exit`.

## Consequences

- A restart of `mica-node` no longer reads to containerd as the exit of every process on the node, so containerd neither kills their VMs nor leaves their Pods restarting containers into a sandbox it has not yet taken for exited.
- A node agent that never comes back leaves containerd's `Wait` open until the shim is shut down or the call is ended; the kubelet's own stop of the Pod still ends it.
- A node agent that comes back without the process in its records answers `NOT_FOUND`, which containerd takes for the exit, so the kubelet recreates the sandbox.

## Signs the decision was wrong

- A Pod whose VM ended while `mica-node` was away stays Running in containerd after `mica-node` is back.
- containerd logs "failed to get task exit status" with `UNAVAILABLE` for a `micad` handler's task.

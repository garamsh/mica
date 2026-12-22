# ADR 0210: resume-node waits until each Sandbox it resumed runs, and names each that does not, amending ADR 0188 item 9

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0188](./0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md) item 9 has `mvmctl cluster resume-node` set each Sandbox `suspend-node` marked `Running`, remove the mark, uncordon the node and return. On garam-dev on 2026-12-22 it exited 0 while the Sandbox's Pod was refused by the node agent and never started, so the operator was told a workspace was back that was not.

## Decision

1. **`resume-node` waits until each Sandbox it resumed runs**, for at most `--timeout`, 10 minutes by default as `suspend-node`'s. A Sandbox runs once a Pod it owns, not being deleted, has the phase `Running`.
2. **It exits 1 naming each Sandbox that does not run in time**, with the phase of its Pod and the Pod's last Warning event, which is where the kubelet puts the node agent's refusal.
3. **The mark `mvmd.garam.sh/suspended-for-node` comes off a Sandbox once it runs**, not when it is set `Running`, so `resume-node` run again waits again for each that did not.
4. **The node is uncordoned before the wait**, since a Pod is not scheduled on a cordoned node.

## Options considered

- **Wait for the Sandbox's `Ready` condition.** It follows the workspace's own readiness probe, so a workspace that was not ready before the reboot would fail its node's resume.

## Consequences

- `resume-node` takes as long as the slowest restore, and a script can act on its exit code.
- On a node the operator had cordoned before `suspend-node`, no Pod is scheduled, so `resume-node` exits 1 after its timeout unless the operator uncordons the node.
- A Pod that boots without its Sandbox's snapshot ([ADR 0199](./0199-a-suspend-snapshot-that-does-not-match-its-pod-is-discarded-and-the-pod-boots-cold-amending-adr-0187-item-6.md)) counts as running; its event `SuspendSnapshotDiscarded` says so.

## Signs the decision was wrong

- A Sandbox is reported as running while its workspace cannot be used, often enough that `Ready` is wanted.
- Nodes with many Sandboxes pass the default timeout while their restores are still progressing.

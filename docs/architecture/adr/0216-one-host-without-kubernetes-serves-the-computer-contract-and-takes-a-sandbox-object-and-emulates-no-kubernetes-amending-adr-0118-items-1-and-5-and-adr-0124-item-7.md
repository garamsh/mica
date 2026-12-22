# ADR 0216: One host without Kubernetes serves the Computer contract and takes a `Sandbox` object, and emulates no Kubernetes, amending ADR 0118 items 1 and 5 and ADR 0124 item 7

> Status: accepted; "v1.0.0" in it means MICA v0.4.0 ([ADR 0224](0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md))
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 5 has a desktop serve the Kubernetes resources at their REST paths, with agent-sandbox's controller run in process and the node agent acting as the kubelet. [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 7 moved that to a next version; none of it is built.
- The imitation's cost is paid by every PC, and its gain is only for clients that write Pods.
- The Computer contract ([ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)) gives a client one way to use a computer on a cluster and elsewhere.

## Decision

1. **On one host without Kubernetes, MICA serves the same Computer contract as on a cluster.**
2. **It takes the same `Sandbox` object to make a computer.**
3. **It emulates no Kubernetes**: no Pods, no claims and no upstream controllers, and no Kubernetes REST paths.

## What this amends

- ADR 0118 item 5: replaced. The owner approved this.
- ADR 0118 item 1: the workspace's interface on a desktop is the Computer contract and a `Sandbox` object, not the agent-sandbox resources.
- ADR 0124 item 7: the single-host store, REST subset and file-backed resources are not built as a Kubernetes subset. The microVM on one host is built in v1.0.0, which is the later version item 7 put it in.

## Consequences

- One host without Kubernetes is in v1.0.0, built as a part of step 3 after the session ([#1086](https://github.com/garamsh/mica/issues/1086)), before Adam and MICA are joined on one PC. The later version [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 7 put it in is v1.0.0.
- A Pod manifest, and a tool that writes Pods, claims or warm pools, cannot be used as it is on a PC. This is what is lost.
- A caller has one provider of computers for a cluster and one for a host, and the same contract against each.
- The one conformance suite that ADR 0118 item 5 ran against single-host mode and a real API server is replaced by the contract's suite.

## Signs the decision was wrong

- Users ask to run on a PC the manifests they run on a cluster, and rewriting them is what stops them.

## Options considered

- **The upstream controller over a small Kubernetes store** (ADR 0118 item 5). Every PC carries the store, the controller and the kubelet's work, and only clients that write Pods gain.

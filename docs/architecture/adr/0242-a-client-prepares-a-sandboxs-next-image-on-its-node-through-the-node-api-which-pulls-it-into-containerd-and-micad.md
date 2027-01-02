# ADR 0242: a client prepares a Sandbox's next image on its node through the node API, which pulls it into containerd and micad

> Status: accepted
> Date: 2026-12-27

## Context

A Sandbox whose image changes is down from the old Pod's end until the new Pod's image is on the node: the kubelet fetches it into containerd, and `micad` fetches it for the VM (garamsh/mica#1449). agent-sandbox does not replace a Pod when the Sandbox's template changes, so the client that changes the image also ends the Pod, by deleting it or by suspending the Sandbox, and it chooses when.

Alternatives: `mica-controller` watching the template and preparing by itself, which has no moment before the Pod's end that it can hold, the client ending the Pod when it likes, and which needs a route from the controller to the node agent that does not exist; `micad` alone fetching the image, which leaves the kubelet's fetch inside the downtime; and a DaemonSet or Job that names the image, which fills every node or needs a scheduler's choice of one.

## Decision

The node API takes `POST .../sandboxes/{name}/prepare` with a body `{"image": "<repository>@<digest>"}`, the action `sandbox.prepare`. The node agent that runs the Sandbox's Pod pulls the image into containerd through its CRI image service, as the kubelet does, and then on the handler's `micad`, each with the credential the Pod holds for the image's registry. The call answers `Ready` when both have it, or `Preparing` when the fetch goes on past a few seconds; the client calls again until `Ready` and then ends the Pod. A Sandbox has one preparation: a call naming another image ends the one that runs. A preparation is bounded at thirty minutes and is not kept across a restart of `mica-node`. `mica-node` is given containerd's socket by `--cri-socket`, and without it refuses the call. The chart gives the socket and the right to `sandboxes/prepare` only with `node.prepareImages`, which is off by default, for the second consequence below.

## Consequences

- A client that prepares first is down for the time of the stop and the boot, not of the fetch.
- The image is fetched with the current Pod's pull secrets. One that only the next template's secrets reach is refused by the registry.
- The kubelet's image garbage collection may remove the image before the new Pod starts, and the scheduler may place that Pod on another node; either way it is fetched as before.
- An image in containerd that no kubelet pulled counts as preloaded to the kubelet's image credential check, so a Pod of another RuntimeClass on the node may run it without credentials of its own, as the kubelet's `imagePullCredentialsVerificationPolicy` allows. A Pod of a MICA RuntimeClass is still checked by `micad`, which asks the registry. An operator whose nodes run other tenants' Pods sets that policy to `AlwaysVerify`.
- `mica-node` pulls through containerd's socket, which it can already reach by running on the node as it does.

## Signs the decision was wrong

- Clients end the Pod without preparing, and the downtime stays the fetch's.
- The new Pod is mostly placed on another node than the one prepared.

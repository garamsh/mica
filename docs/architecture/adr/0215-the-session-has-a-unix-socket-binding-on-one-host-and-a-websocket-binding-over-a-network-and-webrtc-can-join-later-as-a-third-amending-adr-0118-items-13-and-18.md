# ADR 0215: The session has a Unix socket binding on one host and a WebSocket binding over a network, and WebRTC can join later as a third, amending ADR 0118 items 13 and 18

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- `session/v1` ([ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)) carries both frames and control. A client is on the same host as the computer or across a network.
- Browsers and today's terminal call already use WebSocket.
- [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 13 gives a screen by VNC and names WebRTC as the next version, and item 18 lists it among the next version's decisions.
- Nothing of this decision is built.

## Decision

1. **The session's messages are protobuf, in two bindings.**
2. **On the same host: a Unix socket, with frames passed by descriptor.**
3. **Over a network: WebSocket, with control and media on two connections**, so video never delays a stop. Video is H.264 there.
4. **WebRTC can join later as a third binding**, for poor networks.
5. **On a cluster a body near its computer is a preference, not a condition**: garam asks for a body on its computer's node.

## What this amends

- ADR 0118 items 13 and 18: WebRTC is not owed by the next version; it is a binding that can be added.

## Consequences

- A client over a network decodes H.264. The measured time to a decoded frame, 7 ms, was on one machine; no network path is measured.
- A client that drops the media connection keeps its control connection and its stop.

## Signs the decision was wrong

- Over the networks users have, H.264 on WebSocket stalls behind lost packets so that the screen is not usable.
- Two connections for one session are not passed by a proxy or gateway a client needs.

## Options considered

- **One connection for control and media.** A queued frame would delay a stop.
- **WebRTC first.** Browsers and today's terminal call already use WebSocket; WebRTC is kept as a third binding for poor networks.
- **Frames as bytes on the same host.** Pixels through a socket took 3.9 ms against 13 µs by reference, measured on a busy PC in adam's spike.

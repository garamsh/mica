# ADR 0217: The desktop OS sandbox belongs to Adam, engine plugins move to Adam's images, and MCP is an adapter at the Computer contract's edge, amending ADR 0123, ADR 0124 items 2, 7 and 9, and ADR 0183 item 1

> Status: accepted; "v1.0.0" in it means MICA v0.4.0 ([ADR 0224](0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md))
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 2 gives a desktop bot's process sandbox to garam, item 7 leaves how an engine meets a desktop microVM to a next version, and item 9 withdraws the workspace MCP of [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md).
- [ADR 0183](./0183-an-engine-plugin-is-a-feature-in-plugins-engines-that-keeps-the-vendors-official-binary-unchanged-under-usr-local-and-a-workspace-gives-the-engine-a-model-routes-placeholder-and-the-gateways-llm-listener-as-its-key-and-api-base.md) item 1 keeps the engine plugins in this repository.
- The design of v1.0.0 gives one body for one agent to a new project, [Adam](https://github.com/garamsh/adam/blob/dev/docs/architecture/README.md), which runs engines and plugins. Nothing of this decision is built.

## Decision

1. **The desktop's OS sandbox belongs to Adam, not garam.** It has no VM (bubblewrap on Linux, Seatbelt on macOS), lives in adam as a connection plugin that registers commands and files, and confines Adam's engines and plugins. It does not serve MICA's Computer contract ([ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) item 1), and it cannot sleep. MICA still has no process-sandbox mode.
2. **`plugins/engines` moves to Adam's images.** Until Adam's images hold them, they stay here.
3. **MCP is not the inner contract.** An MCP adapter at the Computer contract's edge is added if a client wants one.

## What this amends

- ADR 0124 item 2: the desktop sandbox is Adam's. The reasons MICA has no process-sandbox mode stand.
- ADR 0124 item 7: how an engine meets a desktop computer is Adam's.
- ADR 0124 item 9, and ADR 0123: what stays withdrawn is MCP as the path an engine works by. An adapter for a client that wants one is allowed.
- ADR 0183 item 1: the engine Features leave this repository when Adam's images hold them. Items 2 to 4 are what a gateway and a computer still owe an engine.

## Consequences

- A user takes the engine plugins from Adam, not from this repository.
- garam-bot's ADR 0099, which gives the desktop sandbox to garam, is another repository's to amend.

## Signs the decision was wrong

- Someone who uses MICA without Adam needs an engine plugin and has to build it.
- Clients each write their own MCP adapter, and the copies differ.

## Options considered

- **The desktop sandbox stays garam's.** Adam alone on a PC would need garam.
- **The sandbox in MICA.** `micad` is a microVM runtime; a process behind its API would leave most of it empty.
- **Keep engine plugins here.** MICA holds no brain and does not know what uses it.
- **MCP as the contract of the computer.** Requests and answers in text, with no stop, no frames and no order.

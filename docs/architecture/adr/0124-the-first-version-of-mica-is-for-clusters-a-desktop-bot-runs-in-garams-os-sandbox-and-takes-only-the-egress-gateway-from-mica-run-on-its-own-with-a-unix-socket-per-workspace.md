# ADR 0124: The first version of MICA is for clusters; a desktop bot runs in garam's OS sandbox and takes only the egress gateway from MICA, run on its own with a Unix socket per workspace, amending ADRs 0118, 0119, 0120, 0122 and 0123

> Status: accepted; items 4 to 6, and the gateway as a part of MICA, superseded by [ADR 0151](./0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md); items 2, 7 and 9 amended by [ADR 0217](./0217-the-desktop-os-sandbox-belongs-to-adam-engine-plugins-move-to-adams-images-and-mcp-is-an-adapter-at-the-computer-contracts-edge-amending-adr-0123-adr-0124-items-2-7-and-9-and-adr-0183-item-1.md); item 7 also by [ADR 0216](./0216-one-host-without-kubernetes-serves-the-computer-contract-and-takes-a-sandbox-object-and-emulates-no-kubernetes-amending-adr-0118-items-1-and-5-and-adr-0124-item-7.md); sluice is a part of MICA again, its code still sluice's, by [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

sauce decided on 2026-12-16, relayed by cupa (COO), that a desktop bot runs in an OS sandbox around the whole engine process, with the engine's own tools and the PC's own login, and that a desktop microVM is the next version. An organization's cluster keeps the microVM, with the agent and its plugins inside it and an API key. "The VM as a tool", which would have turned an engine's own tools off and given it a workspace MCP instead, is withdrawn; it is the decision [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) recorded.

garam already has a host sandbox for its bots. What it lacks on a PC is the gateway that limits where a bot connects and puts in secrets. `mica-egress` is that program, but it tells workspaces apart by source address, and on a PC every bot's connection comes from loopback. It also does not build for macOS: the one place that fails is the `IP_FREEBIND` option in `egress/internal/gateway/address.go`, checked by building it for darwin/arm64 and darwin/amd64 with that option replaced.

## Decision

1. **The first version of MICA is for clusters.** Its workspaces are Sandboxes on a MICA RuntimeClass on a cluster an organization runs. On a desktop micad provides one thing: the egress gateway, run on its own.
2. **garam sandboxes a desktop bot's process; micad has no process-sandbox mode.** micad is a microVM runtime ([ADR 0001](./0001-micad-is-a-containerd-like-microvm-runtime-that-does-not-know-gaon.md)); garam already has the host sandbox; and a process behind the Sandbox API would leave most of it empty: no image, root disk, snapshot, sleep depth or node wake. What the sandbox allows, and the platforms it supports, are garam's to decide.
3. **The engine uses the PC's own login.** It runs on the PC unmodified, as the user signed it in. Nothing of micad's reads, keeps or moves the login, and a host with no secret bound to it passes through the gateway as a tunnel it does not open ([ADR 0111](./0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md)). This closes [ADR 0119](./0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 3.
4. **The gateway runs on its own.** `mica-egress` runs as the PC user's process, started by garam, with no node agent, mica-hostd, system user or systemd unit. Its policy and sealed secrets come over its control socket, as they do from mica-hostd; it reads no `EgressPolicy` there. It runs on Linux and macOS, and a release carries its binaries for both.
5. **A workspace may be a Unix socket instead of a source address.** A workspace in the gateway's table names either its source address or its sockets, never both: one for the proxy and one for the LLM listener. The gateway creates each socket with mode 0600, and a connection's workspace is the one whose socket it came in on. A table whose workspaces all have sockets names no listen address, and the gateway then opens no TCP listener. A cluster keeps source addresses, unchanged.
6. **What the socket does and does not prove.** Every bot of a PC runs as the same user, so the socket's mode does not separate bots. garam's sandbox does: a bot's sandbox reaches its own sockets and no other bot's, has no other way out, and reaches neither the control socket nor the gateway's key and state directories.
7. **Next version, for a desktop:** the microVM and the single-host store, REST subset and file-backed resources that serve it; plugins and `TrustPolicy` on a PC; and nested virtualization, GPU and an Android emulator. How an engine meets that microVM is decided with it.
8. **Next version, on a cluster too:**
   - **The `android` plugin, GPU passthrough and the NVIDIA guest kernel.** On a cluster they wait for the measurement [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 14 asks for, and the PC was their only first-version user.
   - **Cloud Hypervisor v55.** Its on-demand restore serves `mica-computer`, which no first-version default uses. The class stays, on v54.0.
9. **The workspace MCP is withdrawn, not postponed.** No engine's own tools are turned off for it, on a desktop or on a cluster, where the engine is inside the VM and its tools already run there. Of [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) only two things remain: the preview URL (item 3) and the engine plugin (item 7). A port is exposed by a call to the node API, which answers the URL and carries the request to the guest's port. The MCP servers a bot has are garam's and are offered the same everywhere.

## What this amends

- [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md): items 3 (a desktop's default class), 5, 14 and 19 move to the next version, as do the desktop parts of items 1, 8, 15 and 17, so numbers are taken on the test cluster only. Item 6's `EgressPolicy` is a cluster's. Item 10's split of secrets stands, a PC's gateway being the one of item 4. Item 11 is closed by item 3 here.
- [ADR 0119](./0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 3 is closed by item 3 here, in place of ADR 0123's closing.
- [ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 1: a personal bot runs on the user's PC in garam's sandbox, not in a workspace of MICA's.
- [ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md): item 15 and the desktop half of item 13 move to the next version, and item 14's defaults are six, without `android`.
- [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md): items 1, 2, 4, 5, 6 and 8 are withdrawn (item 9). Item 3 is a cluster's only, asked for through the node API. Item 7 stands without its workspace MCP.
- [ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) items 1 and 4 and [ADR 0083](./0083-the-egress-gateway-is-a-host-service-mica-starts-and-manages-puts-in-a-short-lived-token-where-the-provider-issues-one-and-substitutes-only-in-headers-unless-a-secret-opts-in-to-the-body-or-query-amending-adr-0081.md) item 2: a workspace is its source address or its socket (item 5), and a garam desktop without micad does use the gateway (item 4).

## Consequences

- A desktop bot shares the PC's kernel, so its isolation is weaker than a microVM's until the next version.
- A sandbox around the whole engine lets the engine's own shell read what the engine can, its login included, and the gateway cannot stop it being sent to a host the bot is allowed. Narrowing that is garam's.
- The gateway's control API is internal to one release (naru/egress.md), so garam takes the binary and `lib/egressapi` from the same release.
- A desktop needs no KVM, and the first version is tested on clusters only, the gateway excepted.

## Signs the decision was wrong

- A bot escapes the OS sandbox, or users need what it cannot give (another OS, root, a nested VM) before the desktop microVM arrives.
- The engines' sign-ins do not work inside garam's sandbox on macOS.
- The gateway's two ways to know a workspace drift, so a rule holds for one and not the other.

## Options considered

- **A process-sandbox RuntimeClass in mica.** One API for both places, but a second isolation model in a microVM runtime, most of the API unanswered, and garam's sandbox built twice.
- **A loopback port per workspace.** Any process of the PC can connect to a loopback port, so it would need a credential; a socket is a file the sandbox shows to one bot.
- **A credential in the proxy's URL.** The bot could read and pass it on, and the gateway reads no credential of a workspace's (ADR 0083 item 2).

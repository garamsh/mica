# ADR 0123: The Guest Agent serves the workspace MCP (shell, files, terminal and ports) to an engine on the PC or in the VM, with a short token the node agent issues, and a desktop engine runs on the PC, amending ADR 0118 item 11 and ADR 0119 item 3

> Status: accepted; items 1, 2, 4, 5, 6 and 8 withdrawn, and items 3 and 7 amended, by [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md); what ADR 0124 withdrew amended by [ADR 0217](./0217-the-desktop-os-sandbox-belongs-to-adam-engine-plugins-move-to-adams-images-and-mcp-is-an-adapter-at-the-computer-contracts-edge-amending-adr-0123-adr-0124-items-2-7-and-9-and-adr-0183-item-1.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

sauce decided on 2026-12-16, relayed by cupa (COO), how an agent engine (Claude Code, Codex and others) uses a workspace: "the VM as a tool". A bot's settings turn its workspace on or off. With it on, the engine gets the VM's tools (shell, files, terminal, ports) and its own built-in tools are turned off, the same for every engine. On a desktop the PC signs in once and the engine runs on the PC, in garam's sandbox, as the vendor's unmodified binary, with only the VM's tools. On an organization's cluster the agent runs inside the VM, with an API key ([ADR 0119](./0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 1). A workspace that is on is made of plugins ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md)). Turning an engine's built-in tools off is garam's adapter's work, per engine, on the processes garam starts; an engine that cannot turn them off is marked as unable to use a workspace. garam's lead and the lead agreed the transport and the token on 2026-12-16.

## Decision

1. **The Guest Agent serves the workspace MCP.** An MCP server over the Streamable HTTP transport, negotiating the MCP revision at initialize as MCP prescribes, at `127.0.0.1` inside the guest and on a vsock port for the host. Commands run as the run configuration's user ([ADR 0048](./0048-the-guest-agent-runs-the-entrypoint-as-a-named-user-and-places-files-from-the-boot-call-in-a-tmpfs-it-alone-mounts.md)), in the run configuration's environment.
2. **Its tools take the shapes engines' own tools have,** so an engine loses little by using them:

   | Tool | Arguments | Result |
   |---|---|---|
   | `exec` | `command` (run by `/bin/sh -c`), `cwd`, `env`, `timeout_ms` (default 120 s, at most 10 min), `background` | exit code, stdout and stderr (each cut to its newest 30 000 characters, marked when cut), duration; with `background`, an exec id |
   | `exec_output` | exec id, offset | new output, whether it ended, its exit code |
   | `exec_kill`, `process_list`, `process_kill` | exec id or pid, signal | the processes or the result |
   | `read_file` | `path`, `offset` and `limit` in lines | numbered lines; an image as MCP image content; other binary content refused with its type |
   | `write_file` | `path`, `content` | written; missing directories made, no link followed ([ADR 0074](./0074-the-guest-agents-write-and-patch-follow-no-link-and-a-write-creates-the-missing-directories-of-its-path.md)) |
   | `edit_file` | `path`, `old_string`, `new_string`, `replace_all`, or a list of such edits applied together | refused when `old_string` is absent, or found more than once without `replace_all` |
   | `list_dir`, `glob` | path, depth or pattern | paths, a glob's newest first |
   | `grep` | regular expression, path, file glob, mode (`content`, `files`, `count`), context lines, case | matches, respecting `.gitignore` |
   | `terminal_open`, `terminal_write`, `terminal_read`, `terminal_resize`, `terminal_close` | | the PTY session of ADR 0118 item 12 |
   | `port_expose`, `port_list`, `port_unexpose` | port | a preview URL |
3. **A preview URL is the node agent's to make.** On a desktop it forwards a local port of the PC; on a cluster the URL is formed from the template the operator or garam gives at connection ([ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 3), and garam serves it.
4. **The token is the node agent's.** A caller asks the node API for a token for one Sandbox and one session; the node agent signs it (Ed25519, `aud` `workspace-mcp`, the Sandbox's uid, the session, at most one hour, renewed by asking again) and the caller gives it to the engine as a bearer token in a file. The Guest Agent checks it only with the node agent's public key, which it receives over vsock at boot and again when the key rotates; it reaches no issuer on the network, so a desktop offline and a VM with no route to garam check it the same way. The node API call that issues it is authorized as every node API call is (ADR 0118 item 10).
5. **The capability is stated.** The Guest Agent states `mcp/v1` when it negotiates its version (ADR 0118 item 12), and the tool list is versioned with it; a tool added later is a new minor of the list. A VM whose agent lacks it is restarted to use it, as ADR 0122 item 16 does for plugins.
6. **On a desktop the engine runs on the PC.** The single-host node agent exposes each Sandbox's workspace MCP at a Unix socket under its runtime directory, forwarded to the guest's vsock port; garam's desktop hub gives that socket, or a loopback port it bridges, and the token file to the engine it starts. The engine's working directory is an empty directory of the bot's own, outside every directory shared with a VM, so nothing a VM writes becomes the engine's configuration. The PC signs in once, the login stays on the PC, and no token or login enters a VM.
7. **On a cluster the engine runs inside the VM.** The engine is a plugin (ADR 0122) built from the vendor's official installer, unmodified; which engine plugins are published is decided per vendor licence, outside this ADR. Its API key reaches the model API only through the gateway's substitution (ADR 0119 item 1): the run configuration holds a placeholder, never the key. The workspace MCP is the same server, at the guest's loopback. Which built-in tools an engine keeps inside the VM is garam's adapter's.
8. **Turning a workspace off** stops offering the workspace MCP for that bot; other MCP servers a bot has are garam's and do not change.

## What this amends

- ADR 0118 item 11 and ADR 0119 item 3 are closed: a desktop personal bot's engine runs on the PC, which signs in once; the VM is the engine's tools and holds no login. The writable share of the PC's login directory that ADR 0119 item 3 was checking is not done.

## Consequences

- garam's adapter turns an engine's built-in tools off per engine and points it at the workspace MCP; an engine that cannot is shown as unable to use a workspace.
- The workspace MCP is the one way tools reach a VM from an engine, on a desktop and a cluster alike; the node API's exec and file calls stay for garam itself.

## Options considered

- **garam's OIDC as the token issuer.** The Guest Agent would need garam's keys and a route to them, which a desktop offline and a VM with no route out do not have.
- **The engine's own tools inside a VM over SSH.** Each engine would need its own remote mode, and on a desktop the login would have to enter the VM.

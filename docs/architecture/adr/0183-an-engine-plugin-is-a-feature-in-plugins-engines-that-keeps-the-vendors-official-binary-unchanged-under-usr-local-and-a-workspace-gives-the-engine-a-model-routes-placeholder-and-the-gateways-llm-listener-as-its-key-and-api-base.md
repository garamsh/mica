# ADR 0183: An engine plugin is a Feature in `plugins/engines/` that keeps the vendor's official binary unchanged under `/usr/local`, and a workspace gives the engine a model route's placeholder and the gateway's LLM listener as its key and API base

> Status: accepted; item 1 amended by [ADR 0217](./0217-the-desktop-os-sandbox-belongs-to-adam-engine-plugins-move-to-adams-images-and-mcp-is-an-adapter-at-the-computer-contracts-edge-amending-adr-0123-adr-0124-items-2-7-and-9-and-adr-0183-item-1.md)
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

On a cluster the engine runs inside the VM as a plugin built from the vendor's official installer, unmodified, and its API key reaches the model API only through the gateway's substitution, the run configuration holding a placeholder ([ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) item 7, kept by [ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9). garamsh/mica#1139 asks for the first two, Claude Code and Codex. Three facts shape them:

- A plugin keeps only what a build wrote under `/usr`, `/opt` and `/etc`; a write into a home refuses the build ([ADR 0152](./0152-mica-plugin-build-installs-a-feature-in-a-builder-machine-keeps-its-writes-under-usr-opt-and-etc-by-a-snapshot-diff-and-plugin-push-signs-with-a-key-as-a-sigstore-bundle-referrer.md) item 3), and its layer is read-only in the VM.
- Claude Code's official installer (`https://claude.ai/install.sh`) downloads a self-contained binary, checks it against the release's manifest and installs it into `~/.local`. Codex's README installs it by npm, which needs Node and writes npm's cache into a home, or from its GitHub release, which carries one statically linked musl binary per architecture.
- A model route's key is put in only at the gateway's LLM listener, at `/llm/<route>/`, for a request that carries the route's placeholder `{mica-route:<route>}` in `x-api-key` or as a bearer token and names a model the route allows ([ADR 0175](./0175-a-clusters-administrator-registers-a-model-or-api-route-as-a-cluster-scoped-egressroute-whose-key-is-a-secret-of-the-gateways-namespace-which-the-node-agent-seals-to-its-gateways-key-and-the-caller-sees-only-its-name.md) item 4, [ADR 0111](./0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md)).

## Decision

1. **Engine plugins are Features in `plugins/engines/<id>/`**, a top-level folder that holds no Go, one directory per engine with its `devcontainer-feature.json` and `install.sh`, and `install-test.sh`, which `make test` runs. Each takes `version`, the vendor's channel or a release, and `prefix`, `/usr/local`, and sets no entrypoint, lifecycle command or container setting. Which of them a release publishes is decided per vendor licence and is not part of the release workflow.
2. **The binary is the vendor's, unchanged, at `<prefix>/lib/<id>/<release>/<program>`, linked from `<prefix>/bin/<program>`.** `claude-code` runs the official installer with a home of its own under `/tmp`, a scratch tree the build drops, and copies the binary it installed out of that home. `codex` downloads the release's musl binary for the machine's architecture from `github.com/openai/codex/releases`, the latest or the release tagged `rust-v<version>`. Each refuses a version that is not a channel or a release, and a binary that reports another release than the one pinned. Neither rebuilds, patches or wraps a binary.
3. **An engine does not update itself.** The layer is read-only, so `claude-code` sets `DISABLE_AUTOUPDATER=1` in its `containerEnv`; a newer engine is a new build of the plugin.
4. **A workspace gives the engine names, never a key.** Its env sets the engine's key to the route's placeholder and its API base to the LLM listener, `http://<gateway.listenAddress>:<gateway.llmPort>/llm/<route>`: `ANTHROPIC_API_KEY` and `ANTHROPIC_BASE_URL` for Claude Code, `OPENAI_API_KEY` and `OPENAI_BASE_URL` (with `/v1`) for Codex. Its `EgressPolicy` names the route. Every model the engine asks for is in the route's `allowedModels`. `plugins/engines/README.md` holds the example; the engine's configuration files and its MCP servers are garam's adapter's.

## Consequences

- A base for an engine plugin needs bash, curl and tar; Claude Code's binary needs glibc unless the installer chose its musl build.
- The plugin's tag carries the Feature's version, and the engine's release is in its config's option values and its path; two engine releases are two builds.
- The listener refuses a request with no `model`, so an engine call such as a `GET` of the model list fails with 403 inside the VM.
- The end-to-end check, a build on a host with KVM and an engine inside a VM reaching a stand-in model API through the gateway, runs on a real node.

## Signs the decision was wrong

- Claude Code's installer stops installing into `~/.local`, or stops reporting its release with `--version`, so the copy out of its home breaks.
- Codex stops publishing a static Linux binary in its releases, or an engine needs an API base the LLM listener's path cannot be.
- Engines need a model list or another call without a model, often enough that the listener has to pass them.

## Options considered

- **npm for both engines.** One installer, but Node in the layer or a `node` plugin required, npm's cache moved out of the home, and a second copy of Node beside the `node` default plugin's under the same paths.
- **Downloading Claude Code's binary directly.** The installer's manifest check would be copied into the Feature, and the bucket it reads is the installer's detail.
- **Engines among the default plugins.** The licence decides publication per vendor; the defaults are published by every release.

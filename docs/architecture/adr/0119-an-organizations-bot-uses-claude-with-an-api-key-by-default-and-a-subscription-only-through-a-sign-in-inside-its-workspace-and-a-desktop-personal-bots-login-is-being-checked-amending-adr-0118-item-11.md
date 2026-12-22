# ADR 0119: An organization's bot uses Claude with an API key by default and a subscription only through a sign-in inside its workspace, and a desktop personal bot's login is being checked, amending ADR 0118 item 11

> Status: accepted; item 3 closed by [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md); item 3 closed, in place of ADR 0123, by [ADR 0124](./0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 11 left how a desktop bot gets its Claude login to sauce, with two options: a sign-in inside each VM, or a `claude setup-token` token given to the guest as a Secret. sauce decided on 2026-12-16, relayed by cupa (COO) to the lead: an organization's bot uses an API key by default, and a subscription only where the user signs in inside the workspace; garam neither keeps nor substitutes a subscription token. sauce dropped both options for a desktop personal bot and set a new condition for it, one sign-in on the PC and no token issued or sign-in made per VM, which cupa is checking with a shared login directory on the PC.

## Decision

1. **An organization's bot, on a server or a cluster, uses Claude with an API key by default.** The key is an organization secret like any other: referred to by name in an `EgressPolicy`, sealed to the cluster's gateway key, and put in by the gateway at its model listener, with the allowed models, limits and metering of [ADR 0111](./0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md) and ADR 0118 items 6 and 10. The key never enters the VM.
2. **A subscription is used only when the user signs in inside the workspace** through its terminal, and the login stays on the workspace's disk. Nothing of ours keeps, substitutes, reads, moves or logs a subscription token.
3. **A desktop personal bot's login is being checked** against sauce's condition: the user signs in once on the PC, and no token is issued and no sign-in made per VM. What is checked is a writable share of the PC's login directory into the workspaces. A later ADR records the outcome. ADR 0118 item 11's two options are withdrawn, and its sentence that the PC's login directory is not mounted is replaced by this check.
4. **No exception to ADR 0118 item 9.** Run configuration holds no secret, and a cluster refuses a `secretKeyRef` env; no Secret type of ours puts a value into the guest's environment.

## Consequences

- The organization's model cost is metered at its gateway, per bot, as ADR 0111 counts it.
- Until item 3 is settled, no login path for a desktop personal bot is built.

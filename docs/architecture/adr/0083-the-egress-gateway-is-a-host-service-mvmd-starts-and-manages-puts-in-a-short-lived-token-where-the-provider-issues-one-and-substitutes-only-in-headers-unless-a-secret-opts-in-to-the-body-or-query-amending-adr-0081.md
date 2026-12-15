# ADR 0083: The egress gateway is a host service mvmd starts and manages, puts in a short-lived token where the provider issues one, and substitutes only in headers unless a secret opts in to the body or query, amending ADR 0081

> Status: accepted; item 1 amended by [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md)
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #920. It replaces item 11 of [ADR 0081](./0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) and amends its items 4, 6, 7 and 16, whose body is not edited. The decision is sauce's, posted on #920 at 2026-12-11T13:14:31Z (https://github.com/garamsh/mvmd/issues/920#issuecomment-7621632706); it replaces the earlier decision on where the gateway lives (https://github.com/garamsh/mvmd/issues/920#issuecomment-7619196102) where the two conflict. garam's side of it is decided on garamsh/garam#2467 (https://github.com/garamsh/garam/issues/2467#issuecomment-7621633328).

## Context

- **Where ADR 0081 put the gateway.** A program of its own repository, which mvmd runs as a host service and garam desktop ships and runs as a user process, so that garam desktop could use the substitution without mvmd installed; every workspace, a sandbox, a container or a microVM, goes out only through it, and a desktop sandbox gets a network of its own through a user network namespace (ADR 0081 items 4, 11 and 16).
- **Why that changed.** Putting a secret in on the way out means something only for a workspace that is isolated: a bot that runs on the host without isolation reads the keyring and the files directly and goes around the gateway. mvmd holds the isolation, so mvmd starts and manages the gateway. The decision names Docker Sandboxes (a microVM with a proxy on the host's side, on a desktop too), Deno Sandbox, and Fly.io's Tokenizer and Sprites as the same shape. The owners' first scope decision on #920 (https://github.com/garamsh/mvmd/issues/920#issuecomment-7619071104, its item 0), which ADR 0081 lists as an option not taken, had already put the gateway in mvmd as a program of its own.
- **garam without mvmd.** garamsh/garam#2467 decides that a garam desktop without mvmd builds no gateway and no desktop sandbox: its MCP servers and tools hold the secrets.
- **What the gateway holds.** ADR 0081 item 6 has the gateway hold a secret's value and put that value in. Some providers issue short-lived tokens from a long-lived credential: a GitHub App's installation tokens, a cloud's temporary credentials, an access token from an OAuth refresh token.
- **Where the gateway puts a value.** ADR 0081 item 7 puts a value in header values only, and rejected the query and the body because an allowed host that echoes what it is sent would hand the workspace the secret.

## Decision

**The egress gateway is part of mvmd, a host service that mvmd starts and manages, and has no repository of its own; a garam desktop without mvmd does not use it. Where a secret's provider supports it, the gateway holds only the long-lived key or refresh token and puts in a short-lived token it obtains for each request; a fixed API key is put in as it is. By default the gateway substitutes only in a request's headers, and a secret opts in to the body or the URL query explicitly.**

1. **The gateway is in mvmd** (replaces ADR 0081 item 11). The gateway is a program of this repository, run on each host that runs Machines as a host service that mvmd starts and manages. No new repository is made for it. Which of mvmd's units starts it, and the gateway's port, are decided in the pull request that implements it.
2. **Which workspaces use it** (amends ADR 0081 item 4). The workspaces that go out through the gateway are the ones mvmd isolates, on a desktop as on a cluster. A garam desktop without mvmd does not use the gateway, so what item 4 says of a sandbox or a container run without mvmd no longer holds. The rest of item 4 stands: the gateway knows a workspace by its source address and holds no credential of the workspace's.
3. **garam's part** (amends ADR 0081 item 16). Where item 16 has garam run the gateway, make the certificates and block the network, mvmd does: it runs the gateway (item 1), the gateway makes its certificates (ADR 0081 item 13), and a Machine's empty default network policy, enforced by mvmd's nftables, blocks the rest of its network (ADR 0081 item 1, ADRs 0012 and 0013). garam stays a caller that puts in the values it keeps in the keyring and the sites each is allowed for (ADR 0081 item 6), and the rest of item 16 stands. How garam turns mvmd on for a user is garamsh/garam#2467's.
4. **Short-lived tokens** (adds to ADR 0081 item 6). Where a secret's provider supports it, the gateway holds only the long-lived key or refresh token and, for each request, obtains a short-lived token with it and puts that token in place of the placeholder: a GitHub App's installation token, a cloud's temporary credentials, an access token from an OAuth refresh. A secret for a service that takes only a fixed API key is put in as it is, as ADR 0081 item 6 has it. The long-lived key or refresh token is the secret's value under item 6: only the gateway holds it, and no one reads it back.
5. **Headers by default** (amends ADR 0081 item 7). By default the gateway puts a secret in only in the request's header values. Substitution in the request's body and in its URL query is turned on explicitly, one secret at a time; a secret that has not turned it on is put in nowhere but the headers. The reason: an allowed host that returns what it was sent would hand the workspace the value through the body. The rest of item 7 stands, its refusals and its rule that the path is never changed among it.

## Options considered

- **A program of its own repository, which garam desktop also ships and runs as a user process** (ADR 0081 item 11, the decision of https://github.com/garamsh/mvmd/issues/920#issuecomment-7619196102). garam desktop could use the substitution without mvmd, but a bot there that is not isolated reads the keyring and the files and goes around the gateway.
- **Every garam workspace through the gateway, with a desktop sandbox on a network of its own by a user network namespace** (ADR 0081 items 4 and 11). It falls with the option above: garamsh/garam#2467 builds no gateway and no such sandbox for a desktop without mvmd.
- **A fixed value for every secret** (ADR 0081 item 6 as written). Nothing to obtain, but the credential the gateway puts in every request is the long-lived one, even where the provider issues a short-lived one.
- **Header values only, for every secret** (ADR 0081 item 7 as written). It is kept as the default; a secret had no way to be put in the body or the query.
- **The body and the query for every secret** (an option ADR 0081 rejected). It stays rejected as the default: an allowed host that echoes the body hands the workspace the value.

## Consequences

- The gateway is built, tested and released with mvmd, and the packages of [ADR 0080](./0080-mvmd-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mvm-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) carry it. How mvmd gives it workspaces, destinations and secrets is a boundary inside one release, which [interfaces.md](../../convention/interfaces.md) does not cover, so ADR 0081's consequence that interfaces.md governs it no longer holds. The pull request that builds the gateway does in this repository what ADR 0081 left to the mvmd pull request that runs it: naru/machines.md, naru/host.md, the Machine API's spec release and conformance scenarios, and the packages.
- A garam desktop without mvmd has no gateway, and its secrets are held as garamsh/garam#2467 decides.
- For a secret with a short-lived token, the gateway reaches the provider to obtain one for each request. When it cannot, it lacks what it would put in, and ADR 0081 item 9 refuses the request.
- A secret whose body or query substitution is turned on is open to the echo the default guards against: its hosts must be services that do not return what they are sent.
- The Machine API's secret resource needs, for each secret, what the gateway needs to obtain a short-lived token from it (item 4) and whether its body and query substitution is on (item 5). #934, open when this was written, builds that resource from ADR 0081 item 6 without them; the spec release that adds them names them.

## Signs the decision was wrong

- garam's users need the substitution where mvmd does not run, and their secrets go to workspaces in environment variables instead.
- Obtaining a short-lived token for each request makes requests fail or slow enough, by the provider's limits or latency, that uses fall back to fixed values.
- Most secrets need their body or query substitution turned on, so the default guards little, or a secret turned on reaches a workspace through a host that echoes it.

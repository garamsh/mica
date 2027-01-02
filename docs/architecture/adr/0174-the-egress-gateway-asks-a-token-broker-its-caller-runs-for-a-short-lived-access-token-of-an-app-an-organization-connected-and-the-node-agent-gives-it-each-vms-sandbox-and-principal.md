# ADR 0174: The egress gateway asks a token broker its caller runs for a short-lived access token of an app an organization connected, and the node agent gives it each VM's Sandbox and principal

> Status: proposed; item 6's connection of a route amended by [ADR 0229](./0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md); items 2 and 7, for a container of a Pod that is not a VM, amended by [ADR 0261](./0261-a-container-of-a-pod-that-is-not-a-vm-gets-its-gateway-socket-through-an-ephemeral-csi-volume-that-names-its-egresspolicy-amending-adr-0174-items-2-and-7.md)
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

An organization connects an app (an OAuth provider such as GitHub, Google or Slack) once, and its bots on every cluster it runs and every PC it registered use it. The caller decided where that app's tokens live (garamsh/garam#2991, 2026-12-18): the caller's server keeps the refresh token, encrypted, and refreshes it in one place. For each use, the server issues a short-lived access token to the egress gateway, which puts it in the request. The bot never sees it, and the server decides whether that bot may use that app.

This differs from the two kinds of credential the gateway takes today:

- **An LLM API key.** It stays a `Secret` of the organization's cluster, which a route names (garamsh/mica#1147). There is no short-lived form of it, and model traffic is too heavy to pass through a server.
- **sluice's `oauthRefresh` provider.** It holds a refresh token in the gateway's own table and refreshes it there, which would put the organization's refresh token on every node.

A Claude subscription is still relayed by no proxy ([ADR 0111](0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md) item 8, [ADR 0119](0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md)).

micad does not know its caller: a cluster's caller reaches it through a program of its own installed in the cluster ([ADR 0125](0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md), which replaced the connection agent of [ADR 0120](0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 3). On a PC, the gateway runs on its own beside the caller's desktop program ([ADR 0124](0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md)). Each workspace's way out already goes through the gateway, which takes a workspace's hosts from the EgressPolicy its Pod names ([ADR 0173](0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md)). The gateway is sluice, a program of another repository ([ADR 0151](0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)).

Alternatives:

- **The caller's server pushes access tokens into the gateway's table** — rejected. The server would need a way into every cluster and every PC. It would also refresh tokens nobody is using, and the table would hold live tokens between uses.
- **The refresh token in a cluster `Secret` and sluice's `oauthRefresh`** — rejected by the caller's decision. Every cluster would refresh on its own, and a PC would need the organization's refresh token.
- **The broker API as a proto of MICA's `lib/`** — rejected. sluice is the program that calls it, it imports no module of MICA, and on a PC MICA is not installed at all. The API belongs to the gateway it serves.
- **The caller's connection agent in micad, as ADR 0120 had it** — rejected, because ADR 0125 already removed it. micad would have to know the caller's server.

## Decision

1. **A token broker.** sluice gains a secret provider `broker`. Its secret names an app connection by name and holds no value. When a request bound to it needs a token, sluice asks a token broker over a versioned gRPC API, `sluice.token.v1.TokenBroker/IssueToken`, whose proto is a module of sluice's repository released under sluice's tag (sluice ADR 0001). The broker is the caller's program. On a cluster it is the caller's in-cluster program, reached at a Service address; on a PC it is the caller's desktop program, reached at a Unix socket the bot's sandbox cannot see. sluice takes that address in one setting, `token_broker` (`unix:///<path>` or `dns:///<host>:<port>`), and knows no other difference between the two.
2. **The request** carries the connection's name and the workspace. On a cluster, the workspace is its Sandbox's namespace, name and uid, and the principal the Sandbox's annotation `mica.garam.sh/principal` holds. The principal is an opaque string the caller sets when it makes the Sandbox, and the broker only compares it with its own record. On a PC, the broker knows the workspace by the socket the request came in on and fills in the principal itself. On a cluster, sluice authenticates with a projected service account token of the gateway's service account, with an audience the install bundle sets, which the broker checks by a TokenReview. On a PC, the socket's permissions are the authentication.
3. **The answer** carries the access token, its expiry, the hosts it may go to, and the header to put it in (a name and a scheme, such as `Authorization: Bearer`). sluice puts it in only for a destination that both the answer's hosts and the workspace's own hosts allow, so neither side alone widens where a token goes.
4. **Who may use what is the broker's decision.** The broker judges from its own record of which bot each Sandbox is and from the organization's list of allowed apps, not from what sluice says. On a refusal, an expired or revoked connection, or a broker that cannot be reached, sluice refuses that request, never sends it without the token, and records the reason without any value.
5. **The token lives only in sluice's memory.** It is kept until the earlier of its expiry and 5 minutes, per workspace and connection, and never goes to disk, logs, events or the control API (a `Value` already prints as `<set>`). A refresh token never leaves the broker. The first version has no revocation push: a revoked connection stops working within 5 minutes, because the broker refuses to issue for it.
6. **A route names a connection.** The model and API route resource (garamsh/mica#1147) gains a second credential source beside a `Secret` reference: `connection`, the name of an app connection, together with the route's hosts and path prefixes. An EgressPolicy still names routes only by name ([ADR 0173](0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 4). A route with `connection` gives the gateway a `broker` secret bound for its hosts.
7. **The node agent gives the gateway each VM's Sandbox and principal.** `mica-node` adds, to each workspace it puts in the gateway's table (ADR 0173 item 6), the Sandbox that owns the Pod (from the Pod's owner reference) and the Sandbox's `mica.garam.sh/principal`. A Pod with no Sandbox owner or no principal gets no `broker` secret, so its connection routes are refused.
8. **The install bundle's values** name the broker's address and the token audience (garamsh/mica#1112). The bundle installs no broker of its own: a cluster with none set gets no `broker` secrets, and its API key routes work as before.

## Consequences

- A bot uses an app the organization connected without ever holding a token, and the same gateway does it on a cluster and on a PC.
- A use waits on one call to the broker at most every 5 minutes per workspace and connection. When the broker is down, an app stops working, but a model does not, since API keys stay in the cluster.
- A node that is taken over can ask the broker for the tokens of the Sandboxes it names. The broker's own record, which Sandbox is which bot, limits that to the connections those bots may use, the same reach the node already has over the requests of the VMs it runs.
- sluice's `oauthRefresh` stays for an operator who keeps their own refresh token in their own cluster; this decision does not use it.
- micad adds one annotation and one field of the route resource. The broker API is sluice's, and the broker is the caller's.

## Signs the decision was wrong

- The 5-minute window after a revocation turns out too long for an organization, and a push is needed after all.
- Calls to the broker show in the latency of the apps' requests, or its availability limits the apps' availability more than the apps themselves.
- Callers other than garam find the principal annotation and the TokenReview audience not enough to tell their workspaces apart.

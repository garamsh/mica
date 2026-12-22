# ADR 0166: The node API records a Sandbox's exposed ports in an annotation, answers each port's URL from the nodeAPI section's template, and passes HTTP and WebSocket to it as the action sandbox.port.proxy, amending ADR 0125 items 6 and 7

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9 keeps one part of [ADR 0123](./0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) on a cluster: a port is exposed by a node API call, which answers the preview URL and carries requests to the guest's port. garam serves the URL and authenticates the person who opens it (garamsh/garam#2998, #3010); the node agent only passes what garam sends on. [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6 names the actions to expose, list and close a port, but no action for passing a request, and every call maps to exactly one action. garamsh/mica#1136 writes the paths as `/sandboxes/{uid}/ports/...`; every node API call already served names its Sandbox as `/v1/namespaces/{namespace}/sandboxes/{name}`, which ADR 0125 item 6 authorizes by.

Alternatives:

- **Keep the exposed ports in the node agent's state file.** The file is the node's; a Pod made again on another node, or a state file lost with its node, would drop every exposure. The Sandbox outlives both, and garam already reads it.
- **Authorize a proxied request as `sandbox.port.expose`.** One grant would then let a caller both open a port and use it, and ADR 0125 item 6 maps each call to one action; a viewer that may only use a preview could not be granted that alone.
- **Serve the proxy on a port of its own, outside the node API.** It would need a credential and an authorization of its own; the node API's already verify the caller garam is.

## Decision

1. **Calls.** On the node API's Sandbox prefix, `PUT .../ports/{port}` exposes a guest port and answers `{"port", "url"}`, the same answer when called again; `GET .../ports` answers `{"ports": [...]}`, lowest first; `DELETE .../ports/{port}` closes one, answering 204 whether it was exposed or not. A port is a decimal from 1 to 65535. The actions are ADR 0125's `sandbox.port.expose`, `sandbox.port.list` and `sandbox.port.close`, each but the listing carrying the port as the action property `port`, which a cached decision is also keyed by.
2. **The record.** The exposed ports are the Sandbox annotation `mica.garam.sh/exposed-ports`, a JSON array of port numbers, which the node agent writes by a merge patch made against the resource version it read and takes off with the last port. It reads the annotation once per Pod uid and keeps it, so a restarted node agent, or a Pod made again, reads the ports back. An annotation that is not such an array is answered `ports-unavailable` and never overwritten.
3. **The URL.** The `nodeAPI` section's `preview.urlTemplate` holds the URL with the placeholders `{port}` and `{sandbox}`, the Sandbox's uid without hyphens; a template holding any other placeholder, or not making an absolute `http` or `https` URL, fails the configuration. Without a template a port is exposed and answered without a URL. First-version URLs are served by garam inside the cluster; a public entry is garamsh/mica#1116's.
4. **The proxy.** `.../ports/{port}/proxy/<path>`, of any method, passes the request to the guest port at the VM's address as `/<path>` with its query, waking a sleeping VM first. It is authorized as a new action, `sandbox.port.proxy`, with the property `port`, checked by the built-in rule as `create` on the subresource `proxy` of `sandboxes`. A port not exposed is `port-not-exposed` 404, a port nothing answers on `port-unreachable` 502. The caller's `Authorization` and `Proxy-Authorization` never reach the guest; its `Forwarded` and `X-Forwarded-*` headers do, so a dev server sees the preview host garam names. A WebSocket's upgrade over HTTP/1.1 is passed on and the connection copied both ways; the node API does not serve RFC 8441's WebSocket over HTTP/2. The request is a use of the VM while it lasts.

## Consequences

- garam's connector grants a viewer `sandbox.port.proxy` apart from the right to expose a port; an operator on the built-in rule adds `create` on `sandboxes/proxy` to the `mica-node-api` ClusterRole (the chart, garamsh/mica#1112), and the node agent's ServiceAccount needs `patch` on `sandboxes`, which the Reporter already has.
- A caller allowed `sandbox.port.proxy` reaches whatever the exposed port serves, as the person who opened the preview; garam's authentication in front is what limits who that is.
- A change to the annotation made by anyone but the node agent is seen after the next restart or the next expose or close, since the node agent keeps what it read.

## Signs the decision was wrong

- garam has to keep its own list of exposed ports beside the annotation, or reads the annotation of a Sandbox whose node has not written it yet.
- Dev servers commonly refuse requests for the guest address as Host, so the proxy has to send the preview host instead.
- A preview's WebSocket has to cross HTTP/2 between garam and the node.

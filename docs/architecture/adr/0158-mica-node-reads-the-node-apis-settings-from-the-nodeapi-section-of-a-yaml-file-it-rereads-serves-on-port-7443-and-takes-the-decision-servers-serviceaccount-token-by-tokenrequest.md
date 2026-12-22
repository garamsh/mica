# ADR 0158: mica-node reads the node API's settings from the nodeAPI section of a YAML file it rereads, serves on port 7443, and takes the decision server's ServiceAccount token by TokenRequest

> Status: accepted
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 10 names the node API's settings under `nodeAPI` and leaves where the node agent reads them, the port it serves on, and some shapes it does not spell out: the attributes an OIDC issuer passes on (kube-apiserver's `claimMappings.extra[]` is CEL, which ADR 0125 item 3 leaves out), the groups of a certificate caller, and how the node agent gets "a projected ServiceAccount token with the audience the operator names" when the configuration holds only the audience. [ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) left the listener to garamsh/mica#1085's next part, garamsh/mica#1168.

## Decision

1. **The settings are a YAML file.** `mica-node --node-api-config <file>` reads the file's `nodeAPI` section, with ADR 0125 item 10's keys and no others; an unknown key, an issuer's name or group prefix left unset, a client of the decision server other than exactly one, or a cache TTL outside 0 to 60 seconds refuses the file. Without the flag the node API is not served and the node agent says so in its log.
2. **The file is reread when it changes,** compared every 10 seconds. A file that loads builds a new authenticator, authorizer and decision cache in place of the old ones, which is how ADR 0125 item 8's "emptied when the configuration changes" is met; a file that does not load leaves the old configuration serving and is logged. The serving pair and every CA or SPIFFE bundle file are compared at most once a second at their next use and reread when changed; a changed file that does not parse leaves the last good one in use.
3. **The node API listens on `:7443`** by default, `--node-api-address` to change it, TLS 1.3 only, asking for a client certificate without requiring one.
4. **Attributes and certificate callers.** A `claimMappings.extra[]` entry is `key` (lowercase) and `claim`, the claim's string or string list passed on as the attribute `key`. A caller from an X.509 CA source or a SPIFFE trust domain has no groups. A presented client certificate is the request's one credential whether or not it verifies, so a certificate that does not verify is refused, not ignored in favour of a token.
5. **The decision server's ServiceAccount token is requested** by TokenRequest for the node agent's own ServiceAccount, with `client.serviceAccountToken.audience`, lasting 10 minutes and renewed at four fifths of that; the node agent's ServiceAccount needs `create` on its own `serviceaccounts/token`, which the chart grants only when the setting is used. The ServiceAccount's name is read from the subject of the token kubelet mounts for the node agent.
6. **What the node does not know is not sent.** The AuthZEN resource carries `namespace`, `name` and `uid`; the Sandbox's labels of ADR 0125 item 6 are not known to the node agent, which reads a Pod from its CRI annotations alone, and are added by garamsh/mica#1176.

## Consequences

- An operator changes issuers, sources, the decision server or the cache without restarting the node agent, and a revoked grant cached under the old configuration ends with the change.
- A decision server reached by a ServiceAccount token costs an extra RBAC grant on the node agent, and TokenRequest calls to the API server every 8 minutes.
- Until garamsh/mica#1176, a decision server's policy cannot match a Sandbox by its labels.

## Signs the decision was wrong

- Operators deliver the settings as a ConfigMap whose updates take longer than the rereading allows for, or as values that the chart cannot render into one file.
- Port 7443 conflicts with something commonly run on nodes with host networking.
- Projected tokens are preferred to TokenRequest because the extra RBAC grant is refused by operators' policies.

## Errata

- 2026-12-20. The decision stands. Item 6 says the Sandbox's labels are not known to the node agent and are added by garamsh/mica#1176. [ADR 0159](./0159-the-node-agent-reads-a-sandboxs-labels-for-the-decision-server-from-the-api-server-at-each-call-by-a-metadata-get-and-caches-a-decision-by-them-amending-adr-0158-item-6.md) amends item 6: the node agent reads the labels from the API server at each call when a decision server is set.

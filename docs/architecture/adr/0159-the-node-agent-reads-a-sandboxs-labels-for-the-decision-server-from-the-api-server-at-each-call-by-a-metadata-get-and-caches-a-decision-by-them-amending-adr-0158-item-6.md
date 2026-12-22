# ADR 0159: The node agent reads a Sandbox's labels for the decision server from the API server at each call by a metadata get, and caches a decision by them, amending ADR 0158 item 6

> Status: accepted
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6 puts the Sandbox's `labels` in the AuthZEN resource's `properties`. [ADR 0158](./0158-mica-node-reads-the-node-apis-settings-from-the-nodeapi-section-of-a-yaml-file-it-rereads-serves-on-port-7443-and-takes-the-decision-servers-serviceaccount-token-by-tokenrequest.md) item 6 left them out: the node agent knows a Pod only from its CRI annotations (namespace, name, uid). The labels a policy means are the `Sandbox`'s (`agents.x-k8s.io/v1beta1`), and agent-sandbox gives its Pod the labels of the Sandbox's Pod template, not the Sandbox's own, so the Pod's labels, which the node could learn by watching its own Pods, are not them. Item 8's decision cache keeps a decision up to 60 seconds, and a decision made on labels since changed must not be reused.

## Decision

1. **The labels are read from the API server at each call,** when a decision server is set, for a Sandbox the node runs: a `get` of `sandboxes` in `agents.x-k8s.io`, `v1beta1`, by namespace and name, as the node agent's own ServiceAccount, asking for a `PartialObjectMetadata` and with `resourceVersion=0`, so the API server answers its own cache and not etcd. The read is within the decision server's timeout.
2. **What has no labels is sent an empty map.** A Sandbox the node does not run is not read, and a Sandbox the API server does not hold (404) has none. Any other failure of the read refuses the call as authorization unavailable, as a decision server's failure does (ADR 0125 item 8), and is not cached.
3. **A decision is cached by the labels too,** with the caller, the action, the Sandbox and its uid, so a change of labels is a new decision; the change is seen as soon as the API server's cache has it.
4. **The node agent's ServiceAccount needs `get` on `sandboxes` in `agents.x-k8s.io`,** cluster-wide, which the chart grants only when a decision server is set, beside ADR 0158 item 5's `create` on its own `serviceaccounts/token`. Without a decision server nothing is read: SubjectAccessReview does not take labels.
5. **The node API needs the API server under every configuration.** A decision server reached by OAuth 2.0 or mutual TLS, with ServiceAccount tokens not accepted, needed none before.

## Consequences

- A decision server's policy can match a Sandbox by its labels, and a relabelled Sandbox is decided again at its next call.
- Each node API call on a Sandbox the node runs costs one metadata read of the API server's cache when a decision server is set, cached decision or not; the decision cache now spares the decision server only.
- The node agent can read the metadata, and by its grant the whole object, of any Sandbox in the cluster by name; RBAC cannot narrow a `get` to the node's own Sandboxes.

## Signs the decision was wrong

- The API server's request rate from node agents grows with node API calls (a busy file or exec client) enough that operators ask to cut it: a watch of Sandbox metadata, or a short cache of labels with the staleness it brings, was the better trade.
- Operators refuse a cluster-wide `get` on `sandboxes` to a DaemonSet's ServiceAccount.
- Policies turn out to match the Pod's labels (those of the template) rather than the Sandbox's.
- agent-sandbox moves `Sandbox` off `v1beta1` without serving that version.

## Options considered

- **Watch the node's own Pods** (`spec.nodeName` field selector) and send their labels. Needs `list` and `watch` on every Pod in the cluster, which RBAC cannot narrow to the node, and gives the template's labels, not the Sandbox's.
- **Watch every Sandbox's metadata** and keep the labels in memory. No read per call and changes seen at once, but `list` and `watch` of every Sandbox on every node, every node holding the whole cluster's Sandboxes, and a watch to keep alive and resynchronize.
- **Cache the labels for a while** apart from the decision. Fewer reads, but a decision would be made on labels up to that long out of date, which the cache key exists to prevent.

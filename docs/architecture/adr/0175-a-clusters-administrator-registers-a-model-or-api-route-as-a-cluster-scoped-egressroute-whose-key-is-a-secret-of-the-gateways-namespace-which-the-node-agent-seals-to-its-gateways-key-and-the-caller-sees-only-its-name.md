# ADR 0175: A cluster's administrator registers a model or API route as a cluster-scoped EgressRoute whose key is a Secret of the gateway's namespace, which the node agent seals to its gateway's key, and the caller sees only its name

> Status: superseded by [ADR 0229](./0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md)
> Date: 2026-12-18

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 6 had the caller seal a secret's value to the gateway's key and write it as a `Secret` of the cluster, as [ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mica-egress-opens-it-amending-adr-0081-item-6.md) has a Machine API caller do; for garam, the user would type the key in garam's screen, and garam would seal it and send it to the cluster. sauce decided otherwise on 2026-12-16 (garamsh/mica#1147): an organization's API keys and model routes are registered in the organization's cluster only, and garam knows only their names. A garam that is broken into must not leak an organization's key, and the cluster's operation and security are the organization's.

garam's operator runs inside the cluster and makes the workspaces from garam's declarations, so garam not taking the value is not enough: the operator's own permissions must not reach the key either, neither by reading it, nor by mounting it in a workspace, nor by sending it to another address.

[ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 4 left `EgressPolicy` naming routes by name only, for this decision to define. [ADR 0174](./0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) item 6 gives a route a second credential source, an app connection, which garamsh/mica#1228 binds. The gateway, sluice at `v0.1.0-dev.2`, takes a secret's value in its table only sealed to one of its keys, which its control API answers (`egressapi.Client.Keys`), and knows nothing of Kubernetes.

Alternatives:

- **garam seals the key and sends it to the cluster** — rejected by sauce's decision. garam would hold every organization's keys in plaintext for a moment, and a broken garam would leak them.
- **The gateway reads the Secrets itself, mounted or watched** — rejected. sluice knows nothing of Kubernetes, and its table is its only input (ADR 0173). A mounted Secret would also put every route's key on every node, bound or not, and adding a route would change the gateway's Pod.
- **A namespaced route** — rejected. A namespace's owner could then write a route that sends a key elsewhere; one administrator's cluster-scoped resource, named by the namespaces' policies, keeps where a key goes in the administrator's hands.
- **A `secretRef` that names a namespace** — rejected. A route then could name a Secret anywhere in the cluster; naming none confines it to the gateway's namespace.
- **The value in plaintext in the table** — rejected. The gateway takes sealed values only (ADR 0104 item 4), and one path for a value stays one path.

## Decision

1. **`EgressRoute`, cluster-scoped, `mica.garam.sh/v1alpha1`.** Its name, a DNS label, is what an `EgressPolicy`'s `routes` names, at most 64 of them. Its spec holds the `hosts` its credential is put in for, in the gateway's grammar; an optional `pathPrefix` (sluice ADR 0002); an optional `llm` with the model API (`anthropic` or `openai`), the `allowedModels` and the `limits` ([ADR 0111](./0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md)), which makes it a model route; and exactly one credential source, `secretRef` (a Secret's `name` and `key`) or `connection` (ADR 0174 item 6). It holds no value. Its CRD is `lib/workspaceapi/egressroutes.yaml`, which the install bundle carries.
2. **The key is a `Secret` of the gateway's namespace.** `mica-node --egress-secret-namespace` names that namespace, and `secretRef` names no namespace, so a route reaches no other Secret. A workspace's Pod mounts only the Secrets of its own namespace, so no workspace can mount a key. The administrator, or a tool such as External Secrets, writes the Secret in plaintext, as any Secret.
3. **The node agent seals it to its gateway's key.** At each pass (5 s, ADR 0173 item 6), `mica-node` lists the routes, reads each route's Secret, checks its value by the gateway's rules (`egressapi.CheckValue`), and seals it to the first key its gateway answers, with every field of the route bound into the seal (ADR 0104 items 1 and 5). It seals again only when the Secret's resource version, the route's fields or the key change, so a changed Secret reaches the gateway at the next pass without a restart. It holds the plaintext only while sealing it. A gateway that answers no key gets the route without a value and refuses its requests.
4. **A route is bound by name.** A workspace whose `EgressPolicy` names a ready route binds it under the placeholder `{mica-route:<name>}` and also reaches the route's hosts. A model route's key is put in only at the gateway's LLM listener, at `/llm/<name>/`, for a model it allows; another route's credential replaces the placeholder in a header of a request to its hosts under its path prefix. The table carries a route only while a running VM's workspace binds it (ADR 0104 item 8), as the secret `route/<name>`. A workspace whose hosts and routes' hosts together pass the gateway's 256 binds none of its routes.
5. **Who may do what.** The administrator writes `EgressRoute`s and the Secrets of the gateway's namespace. The caller's operator is granted `get`, `list` and `watch` on `egressroutes` only, as `lib/workspaceapi/egressroutes-reader.yaml` states, nothing on Secrets and nothing in the gateway's namespace; garam's chart makes its Role from it (garamsh/garam#2992). The node agent is granted `list` on `egressroutes`, `patch` on `egressroutes/status`, and `get` on the Secrets of the gateway's namespace (garamsh/mica#1112).
6. **Status.** Each node agent writes a route's condition `Ready` when it changes: `True` with the reason `Accepted`, or `False` with `KeyMissing` (the Secret or its key is absent, or holds a value the gateway does not take) or `Rejected` (the gateway does not take the spec, or both or neither credential source is set). A `connection` route is `Rejected` until garamsh/mica#1228 binds it. The message names the cause and never a value or a part of one.
7. **No value anywhere else.** No log line, event, status, table or record of micad holds a value or a part of one; the table holds it sealed.
8. **What this amends.** For a workspace on a Kubernetes cluster, it replaces ADR 0104's caller who seals and ADR 0118 item 6's "the caller seals it and writes the Secret": nobody but the administrator holds the value, and the node agent seals it. ADR 0118 item 10's organization's gateway key becomes each node's gateway key. ADR 0104 stays for the Machine API, and a PC's path, where garam gives the gateway's local API a value sealed to that PC's key, is unchanged.

## Consequences

- garam, and its operator, see a route's name, hosts, models and status, and never its key.
- The node agent's ServiceAccount reads every route's Secret in the gateway's namespace. A node that is taken over can read every route's key, which is more than the gateway on that node opens (only the bound ones); an administrator can narrow the grant with `resourceNames`.
- Each node agent reads each route's Secret every 5 s, and every node agent writes the same status when it changes; a write that loses a race is made again at the next pass.
- garam tells a bot its route's placeholder and, for a model route, its path at the LLM listener; neither is secret.

## Signs the decision was wrong

- The API server's load from the Secret reads of every node agent is noticed; a watch replaces the reads.
- Administrators need routes that only some namespaces may name, beyond what the namespaces' policies already choose.
- An organization asks to keep a key out of the node agent's reach, which only a gateway that reads its own Secrets gives.

## Note, 2026-12-23

The decision stands; item 1's `llm` also takes two optional settings, for a gateway that speaks the provider's protocol under a path of its own. `basePath` is that path, in a path prefix's form with no `/` at the end: the gateway sends a workspace's `/v1/messages` to `<basePath>/v1/messages`. `keyHeader`, `x-api-key` or `authorization` (as a bearer token), is the header the key goes in, in place of the provider's own. The node agent binds both into the seal (item 3). A route with neither is sealed and set as before. `pathPrefix` stays a route's without an `llm`.

## Second note, 2026-12-23

The decision stands; item 1's `llm` also takes an optional `remoteTools`, `allow` or `deny`, absent being `allow`. With `deny` the gateway refuses a request that asks the model API to run, fetch or store something itself, which would carry the prompt around the workspace's egress policy ([sluice ADR 0018](https://github.com/garamsh/sluice/blob/9af446101b4a584804f89219a56f8df343a20936/docs/architecture/adr/0018-an-llm-secret-may-deny-the-tools-a-model-api-runs-itself-and-with-deny-only-a-tool-known-to-run-at-the-client-passes.md)). The node agent binds it into the seal (item 3) when the route states it. A route without it is sealed and set as before.

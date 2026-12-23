# The keys of models and APIs on a cluster

How the operator gives a cluster's workspaces a model's or an API's key without any workspace, garam or the caller holding it: the egress gateway's own key, a route registered as an `EgressRoute` with its key in a Secret, replacing and removing a key, and a Secret kept by External Secrets ([ADR 0175](../architecture/adr/0175-a-clusters-administrator-registers-a-model-or-api-route-as-a-cluster-scoped-egressroute-whose-key-is-a-secret-of-the-gateways-namespace-which-the-node-agent-seals-to-its-gateways-key-and-the-caller-sees-only-its-name.md), [ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 2). Installing the chart is [cluster-install.md](./cluster-install.md).

Checked by reading `lib/workspaceapi/egressroutes.yaml`, `deploy/helm/mica/` and ADR 0175, and `cmd/sluice/main.go` of garamsh/sluice at tag v0.1.0-dev.3 for how the gateway reads its keys. No step was run on a cluster.

## Contents
- Who holds what
- The gateway's key
- Registering a route
- A gateway of many models
- Tools the model API runs itself
- Replacing a key
- Removing a route
- A Secret kept by External Secrets

## Who holds what

| Who | Holds | Never holds |
|---|---|---|
| The cluster's administrator | each key, in a Secret of the gateway's namespace (`gateway.namespace`, `mica-gateway` by default), and the `EgressRoute`s | |
| The node agent | `get` on the Secrets of that namespace, and each key in its memory only while it seals it to its gateway's key | the key in a log, event, status or record |
| The egress gateway | its private key, and each key sealed, opened only to put it in a request | |
| garam and the caller | the names of the routes, by `get`, `list` and `watch` on `egressroutes` (`lib/workspaceapi/egressroutes-reader.yaml`) | a Secret, or anything in the gateway's namespace |
| A workspace | the placeholder `{sandbox-route:<name>}` | the key: its Pod mounts only Secrets of its own namespace |

Write a key only into its Secret: not into a value of the chart, an `EgressRoute`, an `EgressPolicy`, a shell history or a ticket.

## The gateway's key

The node agent seals every key to its gateway's X25519 key, which the Secret `gateway.keySecretName` (`sluice-keys`) in `gateway.namespace` holds, one PKCS#8 PEM per file. The chart makes the namespace and never the Secret. Make the key on a machine you trust with it, and the Secret after the chart has made the namespace:

```
openssl genpkey -algorithm X25519 -out gateway.pem
kubectl -n mica-gateway create secret generic sluice-keys --from-file=gateway.pem=gateway.pem
shred -u gateway.pem
```

The gateway reads its keys once, at start (sluice v0.1.0-dev.3), so to replace the key, replace the file in the Secret and restart the gateway: `kubectl -n mica-gateway rollout restart daemonset/sluice`. The node agent seals each route again when its gateway answers a different key, at its next 5-second pass (ADR 0175 item 3).

## Registering a route

A route is a cluster-scoped `EgressRoute`, `sandbox.garam.sh/v1alpha1`, whose name, a DNS label, is what a workspace's `EgressPolicy` names in its `routes`. Its `secretRef` names a Secret of the gateway's namespace and a key in it, and no namespace.

1. Write the Secret:

   ```
   kubectl -n mica-gateway create secret generic anthropic-team --from-file=api-key=<file holding the key>
   ```

2. Write the route. A model route has `llm`: its key is put in only at the gateway's LLM listener, for a model in `allowedModels`, within its `limits`:

   ```yaml
   apiVersion: sandbox.garam.sh/v1alpha1
   kind: EgressRoute
   metadata:
     name: claude
   spec:
     hosts: [api.anthropic.com]
     llm:
       provider: anthropic          # or openai
       allowedModels: [claude-sonnet-5-5]
       limits:
         requestsPerMinute: 60
         tokensPerDay: 2000000
     secretRef:
       name: anthropic-team
       key: api-key
   ```

   An API route has no `llm`; its key replaces the placeholder in a header of a request to its `hosts`, narrowed to a path by an optional `pathPrefix`:

   ```yaml
   apiVersion: sandbox.garam.sh/v1alpha1
   kind: EgressRoute
   metadata:
     name: github-org
   spec:
     hosts: [api.github.com]
     pathPrefix: /repos/example-org/
     secretRef:
       name: github-org
       key: token
   ```

3. Check that every node took it: `kubectl get egressroutes` prints each route's `Ready` and its reason. `True` `Accepted` means the node agents sealed it. `False` `KeyMissing` means the Secret or its key is absent, or holds a value the gateway does not take; `False` `Rejected` means the gateway does not take the spec, or both or neither of `secretRef` and `connection` is set. The message names the cause and never the key.

A route whose credential is a short-lived token of an app connection names `connection` instead of `secretRef`; the token broker of `tokenBroker` issues it ([cluster-install.md](./cluster-install.md) §The token broker's CA).

## A gateway of many models

A model route may name a gateway that speaks `anthropic` or `openai` below a path of its own, with two settings of `llm`:

- `basePath`: the path on the host below which the model API is. The gateway sends a workspace's `/v1/messages` to `<basePath>/v1/messages`. It begins with `/`, does not end with one, and is otherwise in a `pathPrefix`'s form. Absent, the host's root.
- `keyHeader`: the header the key goes in, `x-api-key` or `authorization`, the second as a bearer token. Absent, the provider's own: `x-api-key` for `anthropic`, `authorization` for `openai`.

This route sends the Anthropic Messages protocol to `https://openrouter.ai/api/v1/messages` with the key as a bearer token:

```yaml
apiVersion: sandbox.garam.sh/v1alpha1
kind: EgressRoute
metadata:
  name: many-models
spec:
  hosts: [openrouter.ai]
  llm:
    provider: anthropic
    basePath: /api
    keyHeader: authorization
    allowedModels: [anthropic/claude-sonnet-4.5, openai/gpt-5]
  secretRef:
    name: model-gateway-example
    key: api-key
```

Upgrade the chart before you write such a route. The `EgressRoute` CRD of an older chart does not have the two fields, so the API server drops them: `kubectl`'s default strict validation refuses the manifest, and a client that does not ask for strict validation writes the route without them and gets no error. Such a route reads `Ready` `True`, and its requests go to the host's `/v1/messages` with the provider's own header.

## Tools the model API runs itself

A model API that searches the web, fetches a page, calls an MCP server or runs a plugin does so from its own network, so the prompt leaves around the workspace's `EgressPolicy`. `llm.remoteTools: deny` has the gateway refuse, with 403, a request that asks the model API to run, fetch or store something itself: web search, an MCP server, a plugin or an image by URL among them. `allow`, and a route without the setting, send every request on as before. [sluice ADR 0018](https://github.com/garamsh/sluice/blob/9af446101b4a584804f89219a56f8df343a20936/docs/architecture/adr/0018-an-llm-secret-may-deny-the-tools-a-model-api-runs-itself-and-with-deny-only-a-tool-known-to-run-at-the-client-passes.md) says exactly what passes and what stops.

With `deny`, a client's features that rely on the model API stop working: Claude Code's web search is one, and on OpenAI's Responses API every built-in tool, `shell` and `apply_patch` included. A tool the client runs itself keeps working, its own MCP servers' among them. The prompt still goes to the model API, and through a gateway of many models to whichever provider serves the model; what an allowed model name has that side do, and what the model API's account is set to store or forward, is not stopped.

Upgrade the chart before a route states `remoteTools`, and with it a `gateway.image.tag` the cluster sets itself. An older `EgressRoute` CRD does not have the field, so a client that does not ask for strict validation writes the route without it: the route reads `Ready` `True` and allows everything. A gateway from before the setting refuses the whole table that holds it.

## Replacing a key

Write the new key into the same Secret and key; nothing else changes:

```
kubectl -n mica-gateway create secret generic anthropic-team --from-file=api-key=<file holding the new key> \
  --dry-run=client -o yaml | kubectl apply -f -
```

The node agent seals again when the Secret's resource version changes, so the gateway uses the new key from the next 5-second pass, with no restart of a workspace or a program. Revoke the old key at its provider after the route reads `Ready` `True` again.

## Removing a route

Delete the route first, then its Secret:

```
kubectl delete egressroute claude
kubectl -n mica-gateway delete secret anthropic-team
```

A workspace binds only a route that exists and is ready, and the gateway's table carries a route only while a running workspace binds it (ADR 0175 item 4), so from the node agents' next pass the gateway holds the key no longer; a workspace whose `EgressPolicy` still names the route binds nothing for that name. Deleting the Secret first leaves the route `False` `KeyMissing` until the route goes too.

## A Secret kept by External Secrets

External Secrets writes a route's Secret from your secret store, and the node agent reads it as any Secret, so a key replaced in the store reaches the gateway at the operator's refresh interval plus one pass. The `ExternalSecret` goes in the gateway's namespace, and its target is the Secret the route names. The example uses the API version `external-secrets.io/v1` and a `ClusterSecretStore` of yours named `vault`; write it in the version your External Secrets release serves:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: anthropic-team
  namespace: mica-gateway
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: ClusterSecretStore
    name: vault
  target:
    name: anthropic-team
  data:
    - secretKey: api-key
      remoteRef:
        key: teams/platform/anthropic
        property: api-key
```

The route is the one of §Registering a route, unchanged. External Secrets is the operator's install, and MICA's chart neither installs nor needs it.

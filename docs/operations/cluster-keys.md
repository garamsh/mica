# The keys of models and APIs on a cluster

How the operator gives a cluster's workspaces a model API's key without any workspace, garam or the caller holding it: the egress gateway's own key, a model API registered as a `ModelProvider` with its key in a Secret, replacing and removing a key, and a Secret kept by External Secrets ([ADR 0229](../architecture/adr/0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md), [ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 2). Installing the chart is [cluster-install.md](./cluster-install.md).

Checked by reading `lib/workspaceapi/modelproviders.yaml`, `deploy/helm/mica/` and ADR 0229, and `cmd/sluice/main.go` of garamsh/sluice at tag v0.1.0-dev.3 for how the gateway reads its keys. No step was run on a cluster.

## Contents
- Who holds what
- The gateway's key
- Registering a model API
- A gateway of many models
- Tools the model API runs itself
- Replacing a key
- Removing a model API
- A Secret kept by External Secrets

## Who holds what

| Who | Holds | Never holds |
|---|---|---|
| The cluster's administrator | each key, in a Secret of the gateway's namespace (`gateway.namespace`, `mica-gateway` by default), and the `ModelProvider`s | |
| The node agent | `get` on the Secrets of that namespace, and each key in its memory only while it seals it to its gateway's key | the key in a log, event, status or record |
| The egress gateway | its private key, and each key sealed, opened only to put it in a request | |
| garam and the caller | the `ModelProvider`s, which hold no key, by `get`, `list` and `watch` on `modelproviders` (`lib/workspaceapi/modelproviders-reader.yaml`) | a Secret, or anything in the gateway's namespace |
| A workspace | the placeholder `{sandbox-route:<name>}` | the key: its Pod mounts only Secrets of its own namespace |

Write a key only into its Secret: not into a value of the chart, a `ModelProvider`, an `EgressPolicy`, a shell history or a ticket.

## The gateway's key

The node agent seals every key to its gateway's X25519 key. **You need not make one.** With `gateway.keySecretName` empty, the default, each node's gateway makes a key of its own in memory when it starts, and the node agent seals the providers' keys to it again within seconds of a restart ([ADR 0260](../architecture/adr/0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md)).

To keep the key yourself, set `gateway.keySecretName` to the name of a Secret in `gateway.namespace` that holds it, one PKCS#8 PEM per file. The gateway then makes none, and its Pods wait until the Secret is there. The chart makes the namespace and never the Secret. Make the key on a machine you trust with it, and the Secret, here `sluice-keys`, after the chart has made the namespace:

```
openssl genpkey -algorithm X25519 -out gateway.pem
kubectl -n mica-gateway create secret generic sluice-keys --from-file=gateway.pem=gateway.pem
shred -u gateway.pem
```

The gateway reads its keys once, at start (sluice v0.1.0-dev.3), so to replace the key you keep, replace the file in the Secret and restart the gateway: `kubectl -n mica-gateway rollout restart daemonset/sluice`. The node agent seals each provider's key again when its gateway answers a different key, at its next 5-second pass (ADR 0229 item 3).

## Registering a model API

A model API is a cluster-scoped `ModelProvider`, `sandbox.garam.sh/v1alpha1`, whose name, a DNS label, is what a workspace's `EgressPolicy` names in its `routes`. Its `secretRef` names a Secret of the gateway's namespace and a key in it, and no namespace. Its key is put in only at the gateway's LLM listener, for a model in `allowedModels`; naming it gives a workspace no way to its `host`.

1. Write the Secret:

   ```
   kubectl -n mica-gateway create secret generic anthropic-team --from-file=api-key=<file holding the key>
   ```

2. Write the provider:

   ```yaml
   apiVersion: sandbox.garam.sh/v1alpha1
   kind: ModelProvider
   metadata:
     name: claude
   spec:
     provider: anthropic          # or openai
     host: api.anthropic.com      # with :<port> for a port other than 443
     allowedModels: [claude-sonnet-5-5]
     secretRef:
       name: anthropic-team
       key: api-key
   ```

3. Check that every node took it: `kubectl get modelproviders` prints each provider's `Ready` and its reason. `True` `Accepted` means the node agents sealed it. `False` `KeyMissing` means the Secret or its key is absent; `False` `Rejected` means the gateway does not take the spec or the key's value. The message names the cause and never the key.

## A gateway of many models

A provider may be a gateway that speaks `anthropic` or `openai` below a path of its own, with two settings:

- `basePath`: the path on the host below which the model API is. The gateway sends a workspace's `/v1/messages` to `<basePath>/v1/messages`. It begins with `/`, does not end with one, and holds no dot segment, query or escape. Absent, the host's root.
- `keyHeader`: the header the key goes in, `x-api-key` or `authorization`, the second as a bearer token. Absent, the provider's own: `x-api-key` for `anthropic`, `authorization` for `openai`.

This provider sends the Anthropic Messages protocol to `https://openrouter.ai/api/v1/messages` with the key as a bearer token:

```yaml
apiVersion: sandbox.garam.sh/v1alpha1
kind: ModelProvider
metadata:
  name: many-models
spec:
  provider: anthropic
  host: openrouter.ai
  basePath: /api
  keyHeader: authorization
  allowedModels: [anthropic/claude-sonnet-4.5, openai/gpt-5]
  secretRef:
    name: model-gateway-example
    key: api-key
```

## Tools the model API runs itself

A model API that searches the web, fetches a page, calls an MCP server or runs a plugin does so from its own network, so the prompt leaves around the workspace's `EgressPolicy`. `remoteTools: deny` has the gateway refuse, with 403, a request that asks the model API to run, fetch or store something itself: web search, an MCP server, a plugin or an image by URL among them. `allow`, and a provider without the setting, send every request on as before. [sluice ADR 0018](https://github.com/garamsh/sluice/blob/9af446101b4a584804f89219a56f8df343a20936/docs/architecture/adr/0018-an-llm-secret-may-deny-the-tools-a-model-api-runs-itself-and-with-deny-only-a-tool-known-to-run-at-the-client-passes.md) says exactly what passes and what stops.

With `deny`, a client's features that rely on the model API stop working: Claude Code's web search is one, and on OpenAI's Responses API every built-in tool, `shell` and `apply_patch` included. A tool the client runs itself keeps working, its own MCP servers' among them. The prompt still goes to the model API, and through a gateway of many models to whichever provider serves the model; what an allowed model name has that side do, and what the model API's account is set to store or forward, is not stopped.

A `gateway.image.tag` the cluster sets itself has to be of a release that has the setting: a gateway from before it refuses the whole table that holds it.

## Replacing a key

Write the new key into the same Secret and key; nothing else changes:

```
kubectl -n mica-gateway create secret generic anthropic-team --from-file=api-key=<file holding the new key> \
  --dry-run=client -o yaml | kubectl apply -f -
```

The node agent seals again when the Secret's resource version changes, so the gateway uses the new key from the next 5-second pass, with no restart of a workspace or a program. Revoke the old key at its provider after the `ModelProvider` reads `Ready` `True` again.

## Removing a model API

Delete the provider first, then its Secret:

```
kubectl delete modelprovider claude
kubectl -n mica-gateway delete secret anthropic-team
```

A workspace binds only a provider that exists and is ready, and the gateway's table carries one only while a running workspace binds it, so from the node agents' next pass the gateway holds the key no longer; a workspace whose `EgressPolicy` still names the provider binds nothing for that name. Deleting the Secret first leaves the provider `False` `KeyMissing` until it goes too.

## A Secret kept by External Secrets

External Secrets writes a provider's Secret from your secret store, and the node agent reads it as any Secret, so a key replaced in the store reaches the gateway at the operator's refresh interval plus one pass. The `ExternalSecret` goes in the gateway's namespace, and its target is the Secret the provider names. The example uses the API version `external-secrets.io/v1` and a `ClusterSecretStore` of yours named `vault`; write it in the version your External Secrets release serves:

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

The provider is the one of §Registering a model API, unchanged. External Secrets is the operator's install, and MICA's chart neither installs nor needs it.

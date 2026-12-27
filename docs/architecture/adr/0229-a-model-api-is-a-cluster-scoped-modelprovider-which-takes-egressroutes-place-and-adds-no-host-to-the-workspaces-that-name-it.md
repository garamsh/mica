# ADR 0229: A model API is a cluster-scoped ModelProvider, which takes EgressRoute's place and adds no host to the workspaces that name it

> Status: accepted
> Date: 2026-12-26

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

`EgressRoute` ([ADR 0175](./0175-a-clusters-administrator-registers-a-model-or-api-route-as-a-cluster-scoped-egressroute-whose-key-is-a-secret-of-the-gateways-namespace-which-the-node-agent-seals-to-its-gateways-key-and-the-caller-sees-only-its-name.md)) declares two different things in one kind: a model API, whose key is put in only at the gateway's LLM listener, and any other API, whose credential, a key or an app connection's token, is put in a request on its hosts. An app connection belongs to the workspace that uses it, not to the cluster's administrator, and its hosts may differ from one workspace to the next. A model API is the cluster's, and a workspace needs only its name.

A model is reached at the gateway's LLM listener alone, where the provider's models and `remoteTools` are judged, so naming a provider adds no host.

Alternatives:

- **Keep `EgressRoute` and add to it** — rejected. The kind would go on holding a setting of the cluster and a setting of a workspace together, with fields that apply to one of the two alone.
- **Read both kinds for a time** — rejected. One name would have two sources, and every reader of a route would carry both shapes. The two CRDs exist side by side instead, and each release reads one.
- **Keep the limits on a workspace's requests and tokens** — rejected. A provider declares which models may be asked for; the gateway goes on counting each workspace's usage and reporting it, and what to do about it is the caller's.
- **Go on adding the provider's host** — rejected. A workspace that needs the host otherwise names it in its policy's `hosts`, where its owner reads it.

## Decision

1. **`ModelProvider`, cluster-scoped, `sandbox.garam.sh/v1alpha1`.** Its name is a DNS label. Its spec holds `provider` (`anthropic` or `openai`), `host` (one DNS name, with `:<port>` for a port other than 443, and no `*.`), `secretRef` (`name`, `key`), `allowedModels` (1 to 64), and the optional `basePath`, `keyHeader` and `remoteTools`, with the meanings `EgressRoute`'s `llm` gave them. It has no limits, no connection and no path prefix. Its CRD is `lib/workspaceapi/modelproviders.yaml`.
2. **`EgressRoute` is not read.** `EgressPolicy.spec.routes` and the placeholder `{sandbox-route:<name>}` keep their names and now name `ModelProvider`s.
3. **The key is handled as ADR 0175 had it** (items 2, 3 and 7): a `Secret` of the gateway's namespace, which the node agent reads, checks and seals to its gateway's key, and no value anywhere else. The node agent writes the condition `Ready`, `True` `Accepted`, or `False`: `KeyMissing` for a Secret or key that is absent, and `Rejected` for a spec or a key's value the gateway does not take, which ADR 0175 item 6 had as `KeyMissing`. A caller's operator is granted `get`, `list` and `watch` on `modelproviders` only (`lib/workspaceapi/modelproviders-reader.yaml`); the node agent `list` on `modelproviders` and `patch` on their status.
4. **A provider adds no host.** A workspace whose policy names a ready provider binds it, and its `hosts` stay the policy's. The model is reached at the gateway's LLM listener. The gateway that serves this takes a table only with `workspacePrefixes`, so the node agent gives it the Machine prefixes as those rather than as forbidden ranges.
5. **No chart deletes a CRD of MICA's.** MICA's chart holds the `ModelProvider` CRD and no `EgressRoute` CRD. Each of MICA's CRDs carries `helm.sh/resource-policy: keep`, which Helm reads, and `argocd.argoproj.io/sync-options: Prune=false`, which an Argo CD prune reads. The `ModelProvider` CRD can be applied on its own, before the chart.
6. **The order of an upgrade.** The `ModelProvider` CRD and objects, beside the `EgressRoute`s; then the new release; then a check of what a workspace reaches; then the `EgressRoute`s and their CRD are deleted by name. Going back is the previous release, which reads the `EgressRoute`s that are still there ([cluster-install.md](../../operations/cluster-install.md) §Moving from EgressRoute to ModelProvider).
7. **What this supersedes and amends.** It supersedes ADR 0175. It amends [ADR 0174](./0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) item 6: a route names no connection. The node agent goes on giving the gateway each workspace's Sandbox and principal.

## Consequences

- An `EgressRoute` without `llm`, an API's key or an app connection, has no `ModelProvider`. From this decision until a connection is declared elsewhere, no credential is put in for either.
- The gateway has to serve a provider whose host the workspace's `hosts` lack, so MICA pins a sluice that does.
- A live `EgressRoute` CRD does not carry `Prune=false`, and Argo CD's prune does not read `helm.sh/resource-policy` (v3.6.7: [the prune's check](https://github.com/argoproj/argo-cd/blob/803c55c4f03d8800ec228b9c24dd302c23df2ec1/gitops-engine/pkg/sync/sync_context.go#L348-L357); [the annotation as `Delete=false`](https://github.com/argoproj/argo-cd/blob/803c55c4f03d8800ec228b9c24dd302c23df2ec1/docs/user-guide/helm.md?plain=1#L524)). Under Argo CD with pruning, the operator annotates that CRD before the upgrade, or the prune deletes it and every `EgressRoute` with it.
- A CRD applied by hand carries none of Helm's ownership marks, so an operator who installs with Helm adds them, or the upgrade refuses it.

## Signs the decision was wrong

- Operators register keys for APIs that are no model's and no app's.
- A client of a model cannot use the LLM listener and needs its provider's host.

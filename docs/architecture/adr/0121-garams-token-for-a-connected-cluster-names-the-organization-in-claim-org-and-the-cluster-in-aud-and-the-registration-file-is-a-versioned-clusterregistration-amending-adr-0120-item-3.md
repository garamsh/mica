# ADR 0121: garam's token for a connected cluster names the organization in claim `org` and the cluster in `aud`, and the registration file is a versioned `ClusterRegistration`, amending ADR 0120 item 3

> Status: superseded by [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 3 has the API server trust garam as an OIDC issuer "with a claim naming the organization", and `mvmctl cluster connect` write a registration file, without naming the claim, the audience or the file's version. garam's lead asked on 2026-12-16 for the three, since garam's issuer (garam#3000) and its registration (garam#2999) are built from them.

## Decision

1. **The cluster's id** is a UUID `mvmctl cluster connect` makes once per cluster and keeps in a ConfigMap of the bundle's namespace; a second run reuses it.
2. **garam's token for a cluster** carries:
   - `aud`: `mvmd-cluster:<cluster id>`, so a token for one cluster is refused by another;
   - `org`: the organization's id in garam, a string;
   - `sub`: garam's caller, as garam names it.

   The issuer URL is garam's, given back when the registration is accepted, and `mvmctl cluster connect` writes it into the API server's authentication configuration.
3. **The API server maps the token** by the structured authentication configuration `mvmctl cluster connect` writes: username `garam:<sub>`, group `garam:org:<org>`, and a validation rule that `org` is the organization the cluster was registered for. The namespace Roles of ADR 0120 item 3 are bound to that group. A service account token, ADR 0120's alternative, is bound the same way.
4. **garam reads the organization's `TrustPolicy`, and writes it only where the operator says so** ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 13). `mvmctl cluster connect` binds the group `garam:org:<org>` to a ClusterRole allowing `get`, `list` and `watch` on `trustpolicies` and nothing else, since that resource is cluster-scoped and a namespace Role cannot grant it. With `--allow-trust-policy-write` the ClusterRole allows `create` and `update` too; a later run without the option takes them away. Reading is the default because the cluster's security is its operator's (ADR 0120 item 2): what garam installs is what a signature policy checks, so a garam that could change the policy would not be bound by it.
5. **The registration file** is JSON with `apiVersion: mvmd.garam.sh/v1alpha1` and `kind: ClusterRegistration`, then the fields ADR 0120 item 3 lists, the cluster id, and `trustPolicyAccess`, `read` or `write`, which says whether item 4's option was given, so garam can show it. Its JSON schema is in this repository beside its Go type, and a change that breaks a reader takes a new version.

## Consequences

- garam's issuer (garam#3000) puts `org` and `aud` in every token it gives for a cluster, and its registration (garam#2999) reads `ClusterRegistration` by version.
- A token taken from one cluster's traffic does not work on another cluster.
- By default an organization sets its signature policy with its own cluster tools, and garam only shows it.

## Options considered

- **garam writes the `TrustPolicy` by default,** as garam's lead asked on 2026-12-16 so that the policy could be set on garam's screen. Not the default, for the reason in item 4; the option gives it to an operator who wants it.

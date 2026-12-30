# ADR 0125: The node API authenticates a caller by OIDC/JWT or mutual TLS and authorizes it by OpenID AuthZEN, or by Kubernetes RBAC when no decision server is set, superseding ADR 0120 item 3 and ADR 0121

> Status: accepted; items 6 and 7 amended by [ADR 0166](./0166-the-node-api-records-a-sandboxs-exposed-ports-in-an-annotation-answers-each-ports-url-from-the-nodeapi-sections-template-and-passes-http-and-websocket-to-it-as-the-action-sandbox-port-proxy-amending-adr-0125-items-6-and-7.md); item 2 amended by [ADR 0203](./0203-the-node-api-reads-the-outermost-act-of-a-callers-token-as-its-actor-and-logs-the-caller-and-actor-of-every-allowed-call-amending-adr-0125-item-2.md); items 6 and 8 amended by [ADR 0204](./0204-the-node-api-passes-the-callers-actor-to-the-decision-server-in-context-actor-and-caches-a-decision-per-actor-amending-adr-0125-items-6-and-8.md); items 2, 3 and 6 amended by [ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md); items 6 and 7 amended by [ADR 0232](./0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md); item 3 amended by [ADR 0252](./0252-the-node-api-takes-a-token-bound-to-a-key-only-with-a-dpop-proof-for-the-call-each-proof-once-amending-adr-0125-item-3-and-adr-0232-item-12.md)
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

sauce decided on 2026-12-15, relayed by cupa (COO) in garamsh/mica#1071, that micad holds no authentication or authorization of its own: as Kubernetes does, it takes them from systems outside it through standards, so that an operator can connect their own identity provider and policy engine, or run micad alone. [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) items 10 and 16 left the node API's identity and authorization to this decision.

- The Sandbox resources are authorized by the Kubernetes API server, and the Machine API gives way to them (ADR 0118 item 1), so neither is in scope. The desktop's single-host store is the next version ([ADR 0124](./0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 7), so neither is its mutual TLS (ADR 0118 item 5).
- sauce decided on 2026-12-16, recorded in garamsh/garam#2998 and garamsh/discussions#10 §1 (body revised 2026-12-16), that an organization's cluster runs a program of garam's own that takes workspace declarations from garam and creates them; garam holds no right in the cluster, its server never calls the node API, and the program calls the node API with its own ServiceAccount token. micad does not know garam. That withdraws what [ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 3 and [ADR 0121](./0121-garams-token-for-a-connected-cluster-names-the-organization-in-claim-org-and-the-cluster-in-aud-and-the-registration-file-is-a-versioned-clusterregistration-amending-adr-0120-item-3.md) built on garam calling in: `mica cluster connect`, `mica-connect`, the registration file, garam's Role and the API server trusting garam as an issuer.
- The standards: OpenID Connect Core 1.0 and Discovery 1.0 with JWT (RFC 7519) bearer tokens (RFC 6750); mutual TLS 1.3 (RFC 8446) with an X.509 CA or SPIFFE X.509-SVIDs; the OpenID AuthZEN Authorization API 1.0 (https://openid.net/specs/authorization-api-1_0.html) for a decision server; RFC 9457 for errors; Kubernetes' SubjectAccessReview for RBAC.
- garam's lead proposed AuthZEN names on 2026-12-15 (a comment on garamsh/mica#1071) over the Machine API's resources. The node API acts on a Sandbox only, so the names below are drawn from its calls instead.

## Decision

1. **micad knows no client.** The node API's caller is whatever program the operator grants, a program in the cluster by default, calling with a ServiceAccount token the cluster gives it. A service that connects a cluster to itself does so with such a program of its own, under the operator's RBAC, and micad ships nothing for it: no connect command, no connection agent, no registration file.
2. **Every credential ends as one caller.** A caller is a `name`, a `source` (`oidc`, `x509` or `spiffe`), an `issuer` (the issuer URL, the CA source's name, or the trust domain), `groups`, and `attributes` (a map of string lists). Authorization (items 6 to 8) reads only this. A request carries exactly one credential: a verified client certificate and a bearer token together are refused, as is a request with neither. No caller is anonymous.
3. **OIDC/JWT.** A bearer token is accepted from an issuer the configuration lists, each with its issuer URL, its accepted audiences, an optional discovery URL and CA file, and claim mappings: the claim that is the caller's name (`sub` by default) with a prefix, an optional groups claim with a prefix, and the claims passed on as attributes. The shape is that of the `jwt` entries of kube-apiserver's structured authentication configuration (`AuthenticationConfiguration`, Kubernetes v1.36), without CEL rules.
   - A token is checked locally: `iss` equals the issuer, `aud` holds an accepted audience, `exp` and `nbf` hold with 60 seconds' leeway, `exp - iat` is within the issuer's longest lifetime (1 hour by default), and the signature verifies by the issuer's JWKS with an asymmetric algorithm (RS, PS, ES or EdDSA; `none` and HMAC refused).
   - Keys come from the discovery document over HTTPS, whose `issuer` must equal the configured one; they are refetched on an unknown `kid` at most every 5 minutes, and at least hourly.
   - Every issuer's name prefix is set explicitly, and a name or group that maps to one beginning `system:` is refused, so another issuer cannot speak as a Kubernetes identity.
   - **The cluster's own service account issuer** is an entry that names only its audiences, `mica-node-api` by default. The node agent reads that issuer's discovery document and keys from the API server (`/.well-known/openid-configuration`, `/openid/v1/jwks`) with its own service account, so no URL is configured and the issuer's public host need not be reachable. Its tokens map as the API server maps them: the name `system:serviceaccount:<namespace>:<name>` from `sub`, the groups `system:serviceaccounts` and `system:serviceaccounts:<namespace>`, and the pod and node names in the `authentication.kubernetes.io/` attributes the API server sets. This is the first version's default caller: a projected token with that audience, which kubelet rotates.
   - A token is not sent to the API server for review (TokenReview), so a call costs no API server round trip; a token stays valid after its pod is deleted until it ends, which the longest lifetime bounds.
4. **Mutual TLS.** The node API is served over TLS 1.3 only, and asks for a client certificate without requiring one, so a bearer caller uses the same port. A client certificate is verified, with the client-authentication usage, against the configured sources:
   - **An X.509 CA source**: a name, a CA bundle file, where the caller's name is taken from (the subject's common name, a DNS name or a URI), and a prefix. A certificate with a SPIFFE URI is not judged by these.
   - **A SPIFFE source**: a trust domain and its X.509 bundle, from a file or from the SPIFFE Workload API socket. A certificate with exactly one URI SAN `spiffe://<trust domain>/…` that chains to that domain's bundle is the caller named by that SPIFFE ID. This replaces garamsh/mica#897's design.
   - No revocation list or OCSP is read: a certificate is trusted until it ends, so an operator issues short ones.
5. **Certificates come from the operator's CA, and micad runs no enrollment.** The node agent reads its serving pair and the sources' bundles from files and reloads each when it changes. The serving certificate names the address the node agent writes in its endpoint annotation (ADR 0118 item 4), issued per node agent pod: with cert-manager through its CSI driver from the operator's issuer, ACME (RFC 8555) against the operator's ACME server included; with SPIRE as an SVID; with EST (RFC 7030) by whatever client the operator runs that writes the same files. MICA implements none of these protocols. The node API does not use `mica-signer`, which stays for the Machine API alone until garamsh/mica#1148 removes both.
6. **Authorization asks a decision server by AuthZEN, when the operator sets one.** After authentication each node API call is one Access Evaluation request:

   | AuthZEN member | Value |
   |---|---|
   | `subject` | `type` `caller`, `id` the caller's name, `properties` its `source`, `issuer`, `groups` and `attributes` |
   | `resource` | `type` `sandbox`, `id` `<namespace>/<name>`, `properties` `namespace`, `name`, `uid` and the Sandbox's `labels` |
   | `action` | `name` from the table below; `properties` the path for a file action and the guest port for a port action |
   | `context` | `time` (RFC 3339), `request_id`, `remote_address`, `node` |

   | Node API call | Action |
   |---|---|
   | wake | `sandbox.wake` |
   | pause | `sandbox.pause` |
   | restart ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 11) | `sandbox.restart` |
   | exec | `sandbox.exec` |
   | read, list or search files | `sandbox.file.read` |
   | write, patch or remove files | `sandbox.file.write` |
   | open a terminal | `sandbox.terminal` |
   | expose a port, answering its preview URL (ADR 0124 item 9) | `sandbox.port.expose` |
   | list exposed ports | `sandbox.port.list` |
   | close an exposed port | `sandbox.port.close` |

   - Each node API call maps to exactly one action; a call added later names its action in `lib/nodeapi` and in [workspace.md](../workspace.md), and a call with no action is refused.
   - `decision: true` allows; anything else refuses. The response's `context` is logged by its keys and never returned to the caller.
   - The batch `evaluations` endpoint is not used: a node API call is one action on one Sandbox, and listings go through the API server.
   - A stream (exec, a terminal) is authorized once at its start and not again while it runs, as `kubectl exec` is.
   - A Sandbox the node does not run is authorized by its namespace and name alone, and answered not found only to a caller allowed the action.
7. **Without a decision server, the built-in rule is Kubernetes RBAC.** The caller is allowed an action when a SubjectAccessReview the node agent makes for it (its name, groups, attributes as `extra`, and the namespace) is allowed the verb on the Sandbox's subresource below, of `sandboxes` in `agents.x-k8s.io`. No such subresource is served; RBAC matches the names, as it does `pods/exec`, so an operator grants node API rights with an ordinary Role.

   | Action | Verb | Subresource |
   |---|---|---|
   | `sandbox.wake`, `sandbox.pause`, `sandbox.restart` | `create` | `wake`, `pause`, `restart` |
   | `sandbox.exec`, `sandbox.terminal` | `create` | `exec`, `terminal` |
   | `sandbox.file.read`, `sandbox.file.write` | `get`, `update` | `files` |
   | `sandbox.port.expose`, `sandbox.port.list`, `sandbox.port.close` | `create`, `get`, `delete` | `ports` |

   The bundle ships two ClusterRoles bound to nobody: `mica-node-api`, every verb above, and `mica-workspace-manager`, the agent-sandbox resources, `EgressPolicy` and `SandboxSnapshot`, for the API server. Neither aggregates into Kubernetes' `edit` or `admin`, so no one holds node API rights until the operator binds them. The node agent's own service account is bound to `system:auth-delegator` and `system:service-account-issuer-discovery`.
8. **Fail closed, with a cache and a budget.**
   - A decision server's error, timeout, non-2xx answer or malformed body, and a failed SubjectAccessReview, refuse the call; there is no setting that allows instead.
   - A decision is cached by the caller's source, issuer and name, the action and its properties, and the Sandbox's uid: 5 seconds for an allow and for a refusal by default, each settable from 0 to 60 seconds, the cache bounded and emptied when the configuration changes. A failure is not cached.
   - The decision server's timeout is 250 ms by default. A cached decision adds no network call; an uncached one adds one round trip in the cluster. mica-bench (garamsh/mica#1081) reports ADR 0118 item 17's wakes both ways.
   - The decision server is HTTPS only, found by its `/.well-known/authzen-configuration` document's `access_evaluation_endpoint` unless the endpoint is set directly. The node agent authenticates to it by exactly one of mutual TLS (a client pair), OAuth 2.0 client credentials (RFC 6749 §4.4: token URL, client id, secret file, scopes), or a projected ServiceAccount token with the audience the operator names.
9. **Errors are RFC 9457.** Every error of the node API is `application/problem+json`, its `type` a tag URI `tag:mica.garam.sh,2026:node-api/<name>`, with `title`, `status`, `detail` and `instance` (the request id); no detail carries a credential, a claim's value or a decision server's context. This decision names three:

   | `<name>` | Status | When |
   |---|---|---|
   | `unauthenticated` | 401, with `WWW-Authenticate: Bearer realm="mica-node"` (and `error="invalid_token"` when a token was given) | no credential, two, or one that does not verify |
   | `forbidden` | 403 | the decision or the built-in rule refuses |
   | `authorization-unavailable` | 503, with `Retry-After: 1` | item 8's failures |

   The node API's other problems are `lib/nodeapi`'s (garamsh/mica#1085).
10. **Configuration.** The node agent's configuration holds these under `nodeAPI`, and the chart's values (garamsh/mica#1112) mirror them under the same names:

    | Key | Holds |
    |---|---|
    | `nodeAPI.tls` | `certFile`, `keyFile`: the serving pair |
    | `nodeAPI.authentication.serviceAccount` | `audiences` (default `[mica-node-api]`), `maxTokenLifetime`; `enabled` (default true) |
    | `nodeAPI.authentication.jwt[]` | `issuer.url`, `issuer.discoveryURL`, `issuer.audiences`, `issuer.certificateAuthority`, `claimMappings.username` (`claim`, `prefix`), `claimMappings.groups` (`claim`, `prefix`), `claimMappings.extra[]`, `maxTokenLifetime` |
    | `nodeAPI.authentication.x509[]` | `name`, `certificateAuthority`, `username.from` (`commonName`, `dnsName`, `uri`), `username.prefix` |
    | `nodeAPI.authentication.spiffe[]` | `trustDomain`, and `bundleFile` or `workloadAPISocket` |
    | `nodeAPI.authorization.authzen` | `url` (none: the built-in rule), `evaluationEndpoint`, `timeout`, `certificateAuthority`, and one of `client.tls` (`certFile`, `keyFile`), `client.oauth2` (`tokenURL`, `clientID`, `clientSecretFile`, `scopes`), `client.serviceAccountToken` (`audience`) |
    | `nodeAPI.authorization.cache` | `allowTTL`, `denyTTL`, `size` |

11. **Out of scope.** Sign-in and MFA are the issuer's. A per-caller usage policy (garamsh/mica#900) is the next version, with the policy outside and micad only enforcing it. Reaching the node API from outside the cluster (garamsh/mica#1116) is the next version.

## Who is responsible for what, replacing ADR 0120 item 2's table

ADR 0120 item 2's table stands but for its garam column, which becomes the column of any service whose program runs in the cluster:

| Concern | The cluster's operator (the user) | This repository | A service's program in the cluster |
|---|---|---|---|
| Nodes, Kubernetes, the network, capacity | yes | node requirements, checks | no |
| Installing and upgrading MICA | runs it | the bundle, the order, the compatibility window | no |
| Security of the cluster and its data | yes, and grants each program its roles | secure defaults (items 5, 7, 8) | its own ServiceAccount only |
| The gateway key and organization secrets | holds the private key and registers secrets in the cluster | the sealing format ([ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mica-egress-opens-it-amending-adr-0081-item-6.md)) | refers to a secret by name, holds no value |
| Snapshots and backups | where they are kept, whether S3 is set | the format and the store options | no |
| Which workspaces run, for whom | binds `mica-workspace-manager` and `mica-node-api` to the program | the API and the node API | creates Sandboxes through the API server and calls the node API, as granted |

## What this supersedes and amends

- **ADR 0120 item 3 is superseded** by item 1: no `mica cluster connect`, no `mica-connect`, no Role made for garam, and no API server trusting garam's issuer. A workspace is created through the Kubernetes API by a program in the cluster under the operator's RBAC.
- **ADR 0121 is superseded** whole: there is no cluster id for garam, no garam token, no `ClusterRegistration` and no group `garam:org:<org>`. A program that reads the `TrustPolicy` is granted `get`, `list` and `watch` on it by its operator, like any other role.
- **ADR 0120 item 2's table** is replaced as above; **item 4's bundle** carries neither `mica-connect` nor the node API's Gateway API route, and gains item 7's two ClusterRoles; **item 7's** operator documents say how a program is granted access, not how a cluster connects to garam.
- **ADR 0118 item 10's built-in rule**, "a caller's own workspaces", becomes item 7's RBAC rule; item 16's identity standards are carried out by items 3 and 4.

## Consequences

- A cluster can be run with no decision server and no external issuer: ServiceAccount tokens and RBAC are enough, and every part is a standard an operator already runs.
- An operator who wants another identity provider or policy engine adds an issuer or a decision server to the configuration; nothing in MICA names one.
- The node agent depends on the API server for its keys and SubjectAccessReviews but not per cached call, so a brief API server outage refuses only uncached calls without a decision server.
- A revoked grant lasts up to the cache's time for new calls and the stream's life for an open one.
- garam's decision server and the program it runs in the cluster read these names; garamsh/garam#2948 takes them into its Cedar schema.

## Signs the decision was wrong

- Uncached decisions push the wake from memory past ADR 0118 item 17's 100 ms on the test cluster.
- Operators need a decision per file or per command often enough that per-call caching and the action table do not fit.
- A token kept after its pod's deletion, within its lifetime, is used where a TokenReview would have refused it.
- Callers outside the cluster become the common case before garamsh/mica#1116, so ServiceAccount tokens stop being the default.

## Options considered

- **TokenReview for ServiceAccount tokens.** Refuses a token whose pod is gone, but every new token costs an API server round trip on the fast path and ties it to the API server's availability.
- **The built-in rule as "a caller's own workspaces"** (ADR 0118 item 10), owners kept in an annotation. A rule of ours to maintain and explain; RBAC is what an operator already grants Pods' exec with.
- **One RBAC verb for every action (`update` on `sandboxes`).** Simpler, but who may edit a Sandbox could then exec into it; separate subresources let a Role grant wake without exec.
- **Aggregating `mica-node-api` into `edit` and `admin`,** as Kubernetes does `pods/exec`. Every namespace editor would reach every workspace's shell on install; not aggregating keeps the grant explicit.
- **A setting to allow when the decision server fails.** An outage would then open every workspace; refusing is the only behaviour.
- **AuthZEN `evaluations` for every call.** No node API call evaluates more than one action on one Sandbox.
- **The signer's caller certificates (`mica-signer`) for the node API.** Our own CA and enrollment, which the standards and the operator's CA replace.
- **The resource and action names proposed for the Machine API** (garam's lead, 2026-12-15). The node API has no machine, volume or alias resource.

## Errata

- 2026-12-20: item 8 lists what a decision is cached by without the caller's groups and attributes, which both deciders are given: the SubjectAccessReview carries the groups and the extra, and the AuthZEN subject the same. A decision made for a caller in one group was reused for the same name in another, within the TTL. The decision stands: it is cached by the caller, which includes them. The cache keys by the sorted groups and the attributes too (garamsh/mica#868).

# Changelog

The spec's own versions, [semver](https://semver.org/). Capability versions are in [capabilities.md](capabilities.md). A release is tagged `lib/capabilityapi/v<version>`. Entries up to 1.0.0-rc.10 were written in the garam repository, where tags were `specs/sandbox-capabilities/v<version>`. The tag `specs/sandbox-capabilities/v1.0.0` is not the release 1.0.0 of this spec, and an implementation does not use it: the first release is numbered 1.0.1.

## 1.0.0-rc.11

- The spec moved to MICA's repository, `lib/capabilityapi`, with its history. The Go module is `github.com/garamsh/mica/lib/capabilityapi`. The CRDs are the files of `lib/workspaceapi`. No name moved: they stay under `sandbox.garam.sh`, and capabilities stay `v1`.
- The text now says what MICA does, where the two differed.
- New capability `claim-volume/v1`, which MICA announced and the spec did not define. Conformance: CLM-1 to CLM-3.
- `node-wake`: the node ports of `sandbox.garam.sh/wake-ports` are chosen from a range the operator sets.
- A file patch's body is at most 8 MiB; over it is `file-too-large`.
- New node API call `prepare`, the problem `file-changed`, DPoP-bound tokens and the token lifetime rule.
- Annotations: `suspend-released`, the `devices` field of a plugin entry, and the plugin reasons of devices. The CSI driver of container sockets is described.
- `suspend-memory`, `snapshot`, `template-restore`, the root disk size, `display`, `egress` and `internet-egress` say the conditions MICA has.
- Conformance: BASE-7, SUSP-4, TMPL-5 and MULTI-8 are retired; BASE-9, SUSP-5, TMPL-6 and MULTI-12 take their places.

## 1.0.0-rc.10

- `egress`: an entry of `EgressPolicy.spec.hosts` and of `spec.connections[].hosts` may be one IP address with its port, `192.0.2.7:7443` or `[2001:db8::7]:7443`, so that a Sandbox reaches a service at a stated address and port. The CRD's pattern takes the bracketed IPv6 form, and its descriptions say so.
- `internet-egress`: an internal destination the installation lists may be `<address>:<port>`.
- `internet-egress`: an implementation may let an internal destination that is its own node API, on the node the gateway runs on, be reached by its address and port, where the installation's list and the policy both name it. Every other address and port of that node stays closed.
- Conformance: EGR-14 is new, and INET-11 names that exception.
- The change adds only: every `EgressPolicy` that was accepted still is. `egress` stays at v1, as the spec is before its first release.

## 1.0.0-rc.9

- `snapshot`: new Sandbox annotation `sandbox.garam.sh/engine-inside`, whose one value is `"true"`, written by the caller or the implementation and never taken off. No snapshot is taken of a Sandbox that has it: its `SandboxSnapshot` is `Ready` `False` with the new reason `EngineInside`.
- A template's snapshot holds no engine that a plugin brings.
- `snapshot`: the reason `ClaimMounted`, for a Sandbox whose Pod mounts a PersistentVolumeClaim, of which no snapshot is taken.
- Conformance: SNAP-5 to SNAP-9 are new. TMPL-4 is retired and TMPL-5 takes its place, which leaves an engine out of a prebaked snapshot.
- `snapshot` stays at v1, as the spec is before its first release. A caller that does not know `EngineInside` still reads that the snapshot is not `Ready`, and one that does not know the annotation meets it only on a Sandbox with an engine. Such a caller, if it replaces a whole Sandbox without the annotation, is refused.

## 1.0.0-rc.8

- `internet-egress`, the refused addresses: of IPv6, every address outside `2000::/3` but those of `::ffff:0:0/96` and `64:ff9b::/96`, which are still decided by the IPv4 address they carry. `64:ff9b:1::/48` is refused whole. In `2000::/3`, `3fff::/20` is added, and `2001::/23` takes the place of the four ranges of it that were listed. Of IPv4, `168.63.129.16/32` is added. INET-4 follows. No capability's version changes, as none announces it yet.

## 1.0.0-rc.7

- New kind `ModelProvider` (cluster-scoped): one model API's `provider`, `host`, `basePath`, `secretRef`, `allowedModels`, `keyHeader` and `remoteTools`, with the condition `Ready`.
- `EgressRoute` is removed. Its model API part is `ModelProvider`, without `limits`. Its `connection`, `hosts` and `pathPrefix` are an entry of `EgressPolicy.spec.connections`.
- `EgressPolicy.spec.routes` names `ModelProvider`s, and opens each at the LLM listener alone: a caller that wants a Sandbox to reach a provider's host itself names it in `hosts`. The placeholder `{sandbox-route:<name>}` is unchanged, for a provider and for a connection.
- New capability `internet-egress/v1`: `EgressPolicy.spec.internet`, and the addresses no Sandbox of the class reaches.
- `EgressPolicy` and `SandboxSnapshot` are marked internal, by their description and the annotation `sandbox.garam.sh/internal`.
- Conformance: EGR-3 and EGR-4 are retired; EGR-6 to EGR-13 and INET-1 to INET-11 are new.
- `egress` stays at v1, as the spec is before its first release: a caller writes `hosts` and `routes` as before.

## 1.0.0-rc.6

- `EgressRoute`: `spec.llm` gains three optional fields, `basePath` (the path on the host below which the model API is), `keyHeader` (`x-api-key` or `authorization`) and `remoteTools` (`allow` or `deny`, which refuses a request that asks the model API to run, fetch or store something itself). A route that names none of them behaves as before. No capability's version changes.

## 1.0.0-rc.5

- Node API: when the caller's token carries an `act` claim, an AuthZEN Access Evaluation request carries `context.actor`, built from the outermost `act` only (a nested `act` is not passed on): `{"type": "bot", "id": "<act.sub>", "properties": {"iss": "<act.iss>"}}`, with `properties` left out when that `act` carries no `iss`. A token without `act` gives a request without `context.actor`, and the subject is unchanged either way. No capability's version changes.

## 1.0.0-rc.4

- The spec folder is a Go module, `github.com/garamsh/garam/specs/sandbox-capabilities`, tagged `specs/sandbox-capabilities/v1.0.0-rc.4`, so an implementation can pin the spec by version. It holds no Go code yet, and any Go code added to it depends on the standard library and Kubernetes types alone, never on garam code. No capability, name or behaviour changes.

## 1.0.0-rc.3

Known implementations, and the wording that follows mvmd's own.

- `suspend-snapshot`: the value gains the field `images`, each container's name and image digest, which the next Pod's images must match by name (with `multi-container`).
- Known implementations: mvmd passes BASE-6 from its dev.10 release, refuses a second container and an init container at admission, and has no Sandbox count limit of its own (a `ResourceQuota` on `count/sandboxes.agents.x-k8s.io` is the cluster's). Sharing an `emptyDir` inside the guest, image volumes together with `multi-container`, `images` in `suspend-snapshot` and `multi-container` itself are planned in mvmd#1293 (not yet released). Its dev.11 release uses this spec's names, the audience and ClusterRole `sandbox-node-api`, and `file-conflict`.
- Known implementations: mvmd's dev.12 release announces `multi-container/v1`, admits several containers, init containers and sidecars, mounts `emptyDir` (shared between the containers) and image volumes, ignores PVC, `configMap`, projected and CSI volumes, and refuses `hostNetwork`, `hostPID`, `hostIPC` and privileged containers on its classes.
- The CRD descriptions are the same text in mvmd's CRDs; mvmd takes the spec's wording (mvmd#1297 follow-up).

No capability's version changes.

## 1.0.0-rc.2 (unreleased)

Pod-level multi-container semantics.

- New capability `multi-container/v1`: one sandbox with several regular containers, init containers in order, and sidecars, with the Kubernetes meaning. Without it the implementation refuses, at admission, a Pod with more than one regular container or with an init container (before, refusing a second container was optional).
- Node API: the optional query parameter `container` on `exec`, `terminal`, and the file calls; default the main container (the Pod's `kubectl.kubernetes.io/default-container`, else its first regular container). Ports, the port proxy and sockets are per Pod and take none. A new problem, `container-not-found` (404).
- `suspend-memory` and `snapshot` cover all of a sandbox's containers together. `template-restore` is keyed by all the container images.
- `plugins`: an entry of `sandbox.garam.sh/plugins` may name a `container`; default the main container.
- Conformance: BASE-8 and MULTI-1 to MULTI-11.

mvmd implements it in mvmd#1293.

## 1.0.0-rc.1 (unreleased)

First version.

- Capability announcement: the RuntimeClass annotation `sandbox.garam.sh/capabilities`.
- Basic functions, and v1 of `node-api`, `node-wake`, `suspend-memory`, `snapshot`, `template-restore`, `plugins`, `display`, `grow-disk`, `egress` and `trust-policy`.
- Annotations, conditions and the finalizer under `sandbox.garam.sh`.
- CRDs `EgressPolicy`, `EgressRoute`, `SandboxSnapshot` and `TrustPolicy`, `sandbox.garam.sh/v1alpha1`.
- Workspace node API v1, with problem types `tag:sandbox.garam.sh,2026:node-api/<name>`, the ServiceAccount audience `sandbox-node-api` and the ClusterRole `sandbox-node-api`.
- Conformance statements.

mvmd sizes the root disk from `ephemeral-storage` from its dev.10 release, so it passes BASE-6 from then.

Candidates for a later version: a machine-readable announcement of which Pod volumes an implementation refuses or ignores (documentation only in v1).

Taken from mvmd's `mvmd.garam.sh` contract with only the names changed, except: `grow-disk` has no implementation yet; the root disk is sized from `ephemeral-storage`; the route placeholder is `{sandbox-route:<name>}`; a patch conflict is `file-conflict` (409) rather than `sandbox-not-running`; egress control is not a basic function; the `WWW-Authenticate` realm is not part of the contract.

# Changelog

The spec's own versions, [semver](https://semver.org/). Capability versions are in [capabilities.md](capabilities.md).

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

mvmd does not yet size the root disk from `ephemeral-storage` (mvmd#1289, the next dev release), so it does not pass BASE-6 until then.

Candidates for a later version: a machine-readable announcement of which Pod volumes an implementation refuses or ignores (documentation only in v1).

Taken from mvmd's `mvmd.garam.sh` contract with only the names changed, except: `grow-disk` has no implementation yet; the root disk is sized from `ephemeral-storage`; the route placeholder is `{sandbox-route:<name>}`; a patch conflict is `file-conflict` (409) rather than `sandbox-not-running`; egress control is not a basic function; the `WWW-Authenticate` realm is not part of the contract.
